package parser

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tidwall/gjson"
	"go.kenn.io/agentsview/internal/ctxio"
	"go.kenn.io/agentsview/internal/rawpath"
)

var (
	_ RawCaptureProvider                = (*piProvider)(nil)
	_ StreamingRawCaptureSourceProvider = (*piProvider)(nil)
	_ RawCaptureSourceProvider          = (*piProvider)(nil)
)

// Resolve only aliases supplied by the materializer, including equivalent
// client path spellings. Cleaning is lexical and never probes the worker.
func resolvePiStoredPath(resolve func(string) (string, bool), stored string) (string, bool) {
	if local, ok := resolve(stored); ok {
		return local, true
	}
	normalized := strings.ReplaceAll(stored, `\`, "/")
	cleaned := path.Clean(normalized)
	if strings.HasPrefix(normalized, "//") && !strings.HasPrefix(cleaned, "//") {
		cleaned = "/" + cleaned
	}
	if local, ok := resolve(cleaned); ok {
		return local, true
	}
	return resolve(strings.ReplaceAll(cleaned, "/", `\`))
}

func (p *piProvider) DiscoverRawCaptureSourcesEach(ctx context.Context, yield func(SourceRef) error) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	ctx = withRawCaptureStreamingTraversal(ctx)
	// Unlike ordinary discovery, a missing configured root cannot prove deletions.
	var incomplete error
	var completedRoots []string
	for _, root := range p.sources.roots {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if err := ReportRawCaptureDiscoveryProgress(ctx); err != nil {
			return false, err
		}
		info, err := os.Stat(root)
		if err == nil && !info.IsDir() {
			err = errors.New("raw capture root is not a directory")
		}
		if err != nil {
			incomplete = errors.Join(
				incomplete,
				incompleteDiscoveryError(p.Def.Type, "stat raw capture root", err),
			)
			continue
		}
		canonicalRoot, err := filepath.EvalSymlinks(root)
		if err != nil {
			rootErr, isIncomplete := rawCaptureIncompleteRootError(p.Def.Type, root, err)
			if !isIncomplete {
				return false, errors.Join(incomplete, err)
			}
			incomplete = errors.Join(incomplete, rootErr)
			continue
		}
		reader := ctx.Value(streamingDirectoryReaderContextKey{}).(streamingDirectoryReader)
		active := map[string]bool{}
		var unsafeSources error
		confined := withStreamingDirectoryReader(ctx, func(readCtx context.Context, dir string, yield func(os.DirEntry) error) error {
			resolved, err := filepath.EvalSymlinks(dir)
			if err != nil {
				return err
			}
			if resolved != canonicalRoot && !piPathUnderRoot(canonicalRoot, resolved) {
				return invalidRawCapturePlan("pi raw discovery directory escapes its configured root")
			}
			if active[resolved] {
				return invalidRawCapturePlan("pi raw discovery directory contains a symlink cycle")
			}
			active[resolved] = true
			defer delete(active, resolved)
			return reader(readCtx, dir, yield)
		})
		err = p.sources.discoverDirEach(confined, root, root, func(source SourceRef) error {
			src, ok := source.Opaque.(JSONLSource)
			if !ok {
				return invalidRawCapturePlan("pi raw source has no physical path")
			}
			resolved, err := filepath.EvalSymlinks(src.Path)
			if err != nil || !piPathUnderRoot(canonicalRoot, resolved) {
				if err == nil {
					err = invalidRawCapturePlan("pi raw source escapes its configured root")
				}
				unsafeSources = errors.Join(unsafeSources, incompleteDiscoveryScope(
					p.Def.Type, DiscoveryScope{Root: root, Path: src.Path}, "resolve pi raw source", err,
				))
				return nil
			}
			// Only a completed traversal proves that an earlier overlapping root
			// already covered this source. An incomplete parent scan may leave a
			// nested configured root as the only route to its transcripts.
			for _, earlier := range completedRoots {
				if p.sources.pathAllowedByRoot(earlier, src.Path) && p.sources.pathIncluded(earlier, src.Path) && p.sources.sourcePathAllowedByDescendPath(earlier, src.Path) {
					return nil
				}
			}
			return yield(source)
		})
		err = errors.Join(err, unsafeSources)
		if err == nil {
			completedRoots = append(completedRoots, root)
		}
		if err != nil {
			if cause, ok := discoveryYieldCause(err); ok {
				return false, errors.Join(incomplete, cause)
			}
			rootErr, isIncomplete := rawCaptureIncompleteRootError(p.Def.Type, root, err)
			if !isIncomplete {
				return false, errors.Join(incomplete, err)
			}
			incomplete = errors.Join(incomplete, rootErr)
		}
	}
	return incomplete == nil, incomplete
}

func (p *piProvider) RawCaptureSourcesForChangedPath(ctx context.Context, req ChangedPathRequest) ([]SourceRef, error) {
	// Raw custody includes invalid physical bytes; normalized discovery still filters headers.
	sources, err := p.sources.SourcesForChangedPath(ctx, req)
	if err != nil {
		return nil, err
	}
	confined := sources[:0]
	for _, source := range sources {
		src, ok := source.Opaque.(JSONLSource)
		if !ok {
			continue
		}
		root, rootErr := filepath.EvalSymlinks(src.Root)
		resolved, pathErr := filepath.EvalSymlinks(src.Path)
		if rootErr == nil && pathErr == nil && piPathUnderRoot(root, resolved) {
			confined = append(confined, source)
		}
	}
	return confined, nil
}

// sameCaseInsensitivePathAlias reports whether two differently cased paths
// resolve through one directory entry at every differing component. Requiring
// one matching entry keeps distinct POSIX names separate even when they are
// hard links to the same file.
func sameCaseInsensitivePathAlias(root, firstRel, secondRel string) bool {
	firstRel = filepath.ToSlash(firstRel)
	secondRel = filepath.ToSlash(secondRel)
	if rawpath.Validate(firstRel, rawpath.DefaultMaxBytes) != nil ||
		rawpath.Validate(secondRel, rawpath.DefaultMaxBytes) != nil {
		return false
	}
	if firstRel == secondRel || !strings.EqualFold(firstRel, secondRel) {
		return false
	}
	firstParts := strings.Split(firstRel, "/")
	secondParts := strings.Split(secondRel, "/")
	if len(firstParts) != len(secondParts) {
		return false
	}
	current := root
	for i, firstPart := range firstParts {
		secondPart := secondParts[i]
		if firstPart == secondPart {
			current = filepath.Join(current, firstPart)
			continue
		}
		entries, err := os.ReadDir(current)
		if err != nil {
			return false
		}
		matchedName := ""
		matches := 0
		for _, entry := range entries {
			if strings.EqualFold(entry.Name(), firstPart) && strings.EqualFold(entry.Name(), secondPart) {
				matchedName = entry.Name()
				matches++
			}
		}
		if matches != 1 {
			return false
		}
		current = filepath.Join(current, matchedName)
	}
	return true
}

// piRootRelative is relUnder for a path that must lie below root. Windows
// compares path elements without regard to case, so a directory on a
// case-sensitive volume that differs from root only by case would otherwise
// count as the root. An exact lexical prefix needs no further check. When the
// spelling of the root prefix differs, the filesystem must identify both
// spellings as one directory.
func piRootRelative(root, candidate string) (string, bool) {
	rel, ok := relUnder(root, candidate)
	if !ok {
		return "", false
	}
	prefix := filepath.Clean(candidate)
	if prefix == filepath.Join(root, rel) {
		return rel, true
	}
	for range strings.SplitSeq(rel, string(filepath.Separator)) {
		prefix = filepath.Dir(prefix)
	}
	if !sameRootDirectory(prefix, filepath.Clean(root)) {
		return "", false
	}
	return rel, true
}

// piPathUnderRoot reports whether candidate is root itself or lies below it by
// the spelling check piRootRelative applies. Discovery and changed-path
// confinement use it so a source that planning would reject never reaches a
// queued capture.
func piPathUnderRoot(root, candidate string) bool {
	if filepath.Clean(candidate) == filepath.Clean(root) {
		return true
	}
	_, ok := piRootRelative(root, candidate)
	return ok
}

func piRawCaptureRootRelativePath(configuredRoot, canonicalRoot, candidate string) (string, bool) {
	if rel, ok := relUnder(configuredRoot, candidate); ok {
		return rel, true
	}
	return relUnder(canonicalRoot, candidate)
}

// piRawCaptureProjectedAlias maps an absolute reference through an alternate
// spelling of root, the one alias proof for every alternate-root reference.
// Hosted replay resolves a stored reference by cleaning it, then looking up the
// part below a registered root alias. The entry therefore takes the lexical
// name below a verified alias, and only when that cleaned spelling identifies
// the file the raw reference does: a "link/.." reference may clean to another
// file, which must never claim the name.
func piRawCaptureProjectedAlias(root, path string, info os.FileInfo) (string, string, bool) {
	if !filepath.IsAbs(path) {
		return "", "", false
	}
	clean := filepath.Clean(path)
	if clean != path {
		projected, err := os.Stat(clean)
		if err != nil || !os.SameFile(projected, info) {
			return "", "", false
		}
	}
	// The filesystem or drive root is an ancestor too: a root alias may be it.
	for ancestor := filepath.Dir(clean); ; ancestor = filepath.Dir(ancestor) {
		if target, err := filepath.EvalSymlinks(ancestor); err == nil && sameRootDirectory(target, root) {
			rel, ok := relUnder(ancestor, clean)
			return ancestor, rel, ok
		}
		if ancestor == filepath.Dir(ancestor) {
			return "", "", false
		}
	}
}

// piRawCaptureCaseRootRelative returns candidate's path below root when an
// ancestor of candidate spells root with different letter case.
func piRawCaptureCaseRootRelative(root, candidate string) (string, bool) {
	for ancestor := filepath.Dir(candidate); ; {
		if ancestor != root && sameRootDirectory(ancestor, root) {
			return relUnder(ancestor, candidate)
		}
		parent := filepath.Dir(ancestor)
		if parent == ancestor {
			return "", false
		}
		ancestor = parent
	}
}

func (p *piProvider) PlanRawCapture(ctx context.Context, source SourceRef) (RawCapturePlan, error) {
	if err := ctx.Err(); err != nil {
		return RawCapturePlan{}, err
	}
	src, ok := source.Opaque.(JSONLSource)
	if !ok || src.Root == "" || src.Path == "" {
		return RawCapturePlan{}, invalidRawCapturePlan("pi source is not a discovered local transcript")
	}
	configured := slices.Contains(p.sources.roots, src.Root)
	if !configured || !p.sources.pathAllowedByRoot(src.Root, src.Path) || !p.sources.pathIncluded(src.Root, src.Path) || !p.sources.sourcePathAllowedByDescendPath(src.Root, src.Path) {
		return RawCapturePlan{}, invalidRawCapturePlan("pi source is outside its configured layout")
	}
	root, err := filepath.EvalSymlinks(src.Root)
	if err != nil {
		return RawCapturePlan{}, err
	}
	directory, err := os.OpenRoot(src.Root)
	if err != nil {
		return RawCapturePlan{}, err
	}
	defer directory.Close()

	c := newPiRawCapture(p, src, source.Key, root, directory)
	// Lineage resolution drives capture: every file it reads is a dependency.
	// The primary keeps the shared parser's tolerance of oversized records;
	// parents scan strictly, as local and hosted identity lookups do.
	header, valid := c.read(ctx, src.Path, scanPiSessionHeader)
	if valid && gjson.Valid(header) {
		read := func(path string) (string, bool) {
			return c.read(ctx, path, scanPiSessionHeaderStrict)
		}
		resolvePiLineage(src.Path, header, p.Def.Type, p.Def.IDPrefix, read, p.Config.StoredPathResolver)
	}
	if c.err != nil {
		return RawCapturePlan{}, c.err
	}
	if len(c.plan.Entries) == 0 {
		return RawCapturePlan{}, invalidRawCapturePlan("pi primary is missing")
	}
	return c.plan, nil
}

// piRawCapture accumulates one source's capture plan while lineage
// resolution reads the primary and its parents. The first entry is the
// primary; every later one is a dependency.
type piRawCapture struct {
	p          *piProvider
	src        JSONLSource
	sourceKey  string
	root       string // canonical (symlink-resolved) configured root
	directory  *os.Root
	plan       RawCapturePlan
	seen       map[string]bool
	files      []piCapturedFile
	filePaths  map[string]string
	dirPaths   map[string]string
	err        error
	structural piStructuralParent
}

type piCapturedFile struct {
	logical string
	info    os.FileInfo
}

// piCaptureCandidate is a file that lineage read, located under the root.
type piCaptureCandidate struct {
	logical       string // manifest entry name replay resolves the reference to
	resolved      string // confined physical file whose bytes are captured
	alias         string // alternate root spelling the reference used, if any
	resolvedUnder bool
	info          os.FileInfo
}

// piStructuralParent is the parent a delegated run's directory layout implies.
// Hosted replay derives that relationship from an entry at this name, so only
// the structural parent's own file may claim it.
type piStructuralParent struct {
	path     string
	logical  string
	guarded  bool // OMP reads its structural parent first, so it never conflicts
	conflict bool
}

func newPiRawCapture(p *piProvider, src JSONLSource, sourceKey, root string, directory *os.Root) *piRawCapture {
	c := &piRawCapture{
		p:         p,
		src:       src,
		sourceKey: strings.ReplaceAll(sourceKey, `\`, "/"),
		root:      root,
		directory: directory,
		plan:      RawCapturePlan{ConfiguredRoot: src.Root, CaptureRoot: src.Root, SourceKey: sourceKey},
		seen:      map[string]bool{},
		filePaths: map[string]string{},
		dirPaths:  map[string]string{},
	}
	switch p.Def.Type {
	case AgentOMP:
		c.structural.path = filepath.Dir(src.Path) + ".jsonl"
	case AgentPi, AgentOMO:
		if isPiSubagentPath(src.Path) {
			c.structural.path = piSubagentParentPath(src.Path)
		}
	default:
		// Other Pi-family providers do not use a structural parent path.
	}
	if rel, ok := relUnder(src.Root, c.structural.path); ok {
		c.structural.logical = filepath.ToSlash(rel)
	}
	c.structural.guarded = c.structural.logical != "" && p.Def.Type != AgentOMP
	return c
}

// read captures the file at path, when it belongs in the plan, and returns its
// session header. Custody never depends on the scan: the file is planned
// before its header is read.
func (c *piRawCapture) read(ctx context.Context, path string, scan func(io.Reader) (string, bool, error)) (string, bool) {
	if c.err != nil {
		return "", false
	}
	path, ok := c.localPath(path)
	if !ok {
		return "", false
	}
	if err := ctx.Err(); err != nil {
		c.err = err
		return "", false
	}
	info, err := os.Stat(path)
	c.noteStructuralConflict(path, info, err)
	if os.IsNotExist(err) {
		return "", false
	}
	if err != nil {
		c.failUnderRoot(path, err)
		return "", false
	}
	candidate, ok := c.locate(path, info)
	if !ok || !c.admit(candidate) {
		return "", false
	}
	return c.scan(ctx, candidate.resolved, scan)
}

// localPath maps a stored client path to its materialized entry. An uncaptured
// client reference is not permission to probe the worker.
func (c *piRawCapture) localPath(path string) (string, bool) {
	if resolver := c.p.Config.StoredPathResolver; resolver != nil {
		if local, ok := resolvePiStoredPath(resolver, path); ok {
			path = local
		}
	}
	if c.p.Config.PathRewriter != nil {
		if _, ok := piRawCaptureRootRelativePath(c.src.Root, c.root, path); !ok {
			return "", false
		}
	}
	return path, true
}

// failUnderRoot fails the capture for an unreadable file inside the root. A
// file outside it is an omitted dependency, not a capture failure.
func (c *piRawCapture) failUnderRoot(path string, err error) {
	if pathUnderRoot(c.src.Root, path) {
		c.err = err
	}
}

// noteStructuralConflict detects a reference that spells the structural
// parent's name lexically (through a symlink and "..") but is missing or is
// another file. Replay would invent or misbind the relationship from it, and
// capturing the real parent beside it would let replay rebind the reference.
// Both are then omitted and hosted falls back to filename identity. The raw
// spelling is compared because cleaning would collapse "link/..". Only the
// configured spelling counts: a missing file cannot register a root alias.
func (c *piRawCapture) noteStructuralConflict(path string, info os.FileInfo, statErr error) {
	s := &c.structural
	if !s.guarded || s.conflict || path == s.path {
		return
	}
	underRoot := relUnder
	if statErr == nil {
		underRoot = piRootRelative
	}
	rel, ok := underRoot(c.src.Root, path)
	if !ok || filepath.ToSlash(rel) != s.logical {
		return
	}
	parentInfo, parentErr := os.Stat(s.path)
	s.conflict = statErr != nil || parentErr != nil || !os.SameFile(info, parentInfo)
}

// locate names an existing file by the path hosted replay will resolve its
// reference to. It reports false for a file outside the configured root under
// every verified spelling.
func (c *piRawCapture) locate(path string, info os.FileInfo) (piCaptureCandidate, bool) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		c.failUnderRoot(path, err)
		return piCaptureCandidate{}, false
	}
	// A root spelling that differs only by letter case resolves beneath the
	// canonical root only when the filesystem agrees.
	if _, ok := piRootRelative(c.root, resolved); !ok {
		if caseRel, ok := piRawCaptureCaseRootRelative(c.root, resolved); ok {
			resolved = filepath.Join(c.root, caseRel)
		}
	}
	rel, inRoot := piRootRelative(c.src.Root, path)
	_, resolvedUnder := piRootRelative(c.root, resolved)
	alias := ""
	if !inRoot && resolvedUnder {
		alias, rel, inRoot = piRawCaptureProjectedAlias(c.root, path, info)
	}
	if !inRoot {
		return piCaptureCandidate{}, false
	}
	logical := filepath.ToSlash(rel)
	if c.structural.conflict && logical == c.structural.logical {
		return piCaptureCandidate{}, false
	}
	return piCaptureCandidate{logical: logical, resolved: resolved, alias: alias, resolvedUnder: resolvedUnder, info: info}, true
}

// admit adds candidate to the plan and reports whether its header may be read.
// A dependency the manifest cannot represent is omitted and claims nothing.
func (c *piRawCapture) admit(candidate piCaptureCandidate) bool {
	primary := len(c.plan.Entries) == 0
	// The primary is the longest suffix of its source key under the root, so a
	// longer matching dependency path means the first entry is not the primary.
	if !primary && len(candidate.logical) > len(c.plan.Entries[0].Path) && strings.HasSuffix(c.sourceKey, "/"+candidate.logical) {
		return false
	}
	if !candidate.info.Mode().IsRegular() || !candidate.resolvedUnder {
		if primary {
			c.err = invalidRawCapturePlan("pi primary is outside its configured root or is not a regular file")
		}
		return false
	}
	if c.seen[candidate.logical] {
		return true
	}
	duplicate := c.duplicateOf(candidate)
	// A file already captured under another spelling needs no alternate root:
	// replay recovers it from that entry.
	needsAlias := !primary && duplicate < 0 && candidate.alias != "" &&
		candidate.alias != filepath.Clean(c.src.Root) && !slices.Contains(c.plan.RootAliases, candidate.alias)
	if duplicate < 0 && !c.claim(candidate, primary, needsAlias) {
		return false
	}
	if needsAlias {
		c.plan.RootAliases = append(c.plan.RootAliases, candidate.alias)
	}
	c.seen[candidate.logical] = true
	if duplicate >= 0 {
		// Keep one entry per physical file, preferring the structural spelling
		// so replay resolves it without folding case-sensitive client paths.
		if candidate.logical == c.structural.logical && c.plan.Entries[duplicate].Path != c.structural.logical {
			c.plan.Entries[duplicate].Path = c.structural.logical
			c.files[duplicate].logical = c.structural.logical
		}
		return true
	}
	c.plan.Entries = append(c.plan.Entries, RawCaptureEntry{Path: candidate.logical, LocalPath: candidate.resolved, Appendable: true})
	c.files = append(c.files, piCapturedFile{logical: candidate.logical, info: candidate.info})
	return true
}

// duplicateOf returns the index of an entry that is the same physical file
// under a spelling differing only by letter case, or -1.
func (c *piRawCapture) duplicateOf(candidate piCaptureCandidate) int {
	for i, captured := range c.files {
		if rawpath.PlatformKey(captured.logical) == rawpath.PlatformKey(candidate.logical) &&
			os.SameFile(captured.info, candidate.info) &&
			sameCaseInsensitivePathAlias(c.root, captured.logical, candidate.logical) {
			return i
		}
	}
	return -1
}

// claim reserves candidate's manifest path. It rejects a dependency whose path
// or root alias the manifest contract refuses, or that collides with an entry
// already claimed. The primary's path is validated downstream.
func (c *piRawCapture) claim(candidate piCaptureCandidate, primary, needsAlias bool) bool {
	if !primary && rawpath.Validate(candidate.logical, rawpath.DefaultMaxBytes) != nil {
		return false
	}
	if needsAlias && rawpath.ValidateRootAlias(candidate.alias) != nil {
		return false
	}
	return rawpath.ClaimEntry(candidate.logical, c.filePaths, c.dirPaths) == nil
}

// scan reads the session header of a planned file. os.Root rejects absolute
// symlink targets, so the already validated target is opened beneath the root.
func (c *piRawCapture) scan(ctx context.Context, resolved string, scan func(io.Reader) (string, bool, error)) (string, bool) {
	rel, err := filepath.Rel(c.root, resolved)
	if err != nil {
		c.err = err
		return "", false
	}
	file, err := c.directory.Open(rel)
	if err != nil {
		c.err = err
		return "", false
	}
	defer file.Close()
	header, valid, err := scan(ctxio.Reader{Context: ctx, Reader: file})
	// An oversized record ends a strict scan. It is not a capture failure.
	if err != nil && !errors.Is(err, bufio.ErrTooLong) {
		c.err = err
	}
	return header, valid
}

// parentHeaderLookup preserves local parent resolution, while remote imports
// can read only captured entries beneath their materialized roots.
func (p *piProvider) parentHeaderLookup(resolve func(string) (string, bool)) piHeaderLookup {
	return func(path string) (string, bool) {
		if resolve != nil {
			if local, ok := resolvePiStoredPath(resolve, path); ok {
				path = local
			}
		}
		if p.Config.PathRewriter == nil {
			return piSessionHeader(path)
		}
		for _, root := range p.Config.Roots {
			rel, ok := relUnder(root, path)
			if !ok {
				continue
			}
			directory, err := os.OpenRoot(root)
			if err != nil {
				return "", false
			}
			defer directory.Close()
			file, err := directory.Open(rel)
			if err != nil {
				return "", false
			}
			defer file.Close()
			info, err := file.Stat()
			if err != nil || !info.Mode().IsRegular() {
				return "", false
			}
			// Identity matches local: an oversized record ends the scan and the
			// parent keeps its filename, though its captured bytes stay available.
			header, ok, _ := scanPiSessionHeaderStrict(file)
			return header, ok
		}
		return "", false
	}
}
