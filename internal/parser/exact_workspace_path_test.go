package parser

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAntigravityWorkspacePathRecordedURI(t *testing.T) {
	for _, tc := range []struct{ uri, want string }{
		{"file:///work/proj%20", "/work/proj "},
		{"file:///work/a%5Cb", `/work/a\b`},
		{"file:///C:/work/proj/", `C:\work\proj`},
		{"file://server/share/dir", `\\server\share\dir`},
	} {
		t.Run(tc.uri, func(t *testing.T) { assert.Equal(t, tc.want, antigravityWorkspacePath(tc.uri)) })
	}
}

func TestJunieRecordedWorkspacePath(t *testing.T) {
	for _, tc := range []struct{ recorded, want string }{
		{"/work/proj ", "/work/proj "},
		{"/work/a/../b/", "/work/a/../b/"},
		{" /work/proj", ""},
		{"   ", ""},
	} {
		t.Run(tc.recorded, func(t *testing.T) {
			state := junieParserState{sessionNameFound: true}
			session, _, err := state.session(context.Background(), "", "machine", "session", 0, 0, junieSessionSummary{projectDir: tc.recorded}, true)
			require.NoError(t, err)
			require.NotNil(t, session)
			assert.Equal(t, tc.want, session.Cwd)
		})
	}
}
