package main

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"cosmossdk.io/log/v2"
)

func TestVersionCommand_Error(t *testing.T) {
	logger := log.NewTestLogger(t).With(log.ModuleKey, "cosmovisor")

	rootCmd := NewRootCmd()
	rootCmd.SetArgs([]string{"version"})

	out := bytes.NewBufferString("")
	rootCmd.SetOut(out)
	rootCmd.SetErr(out)

	ctx := context.WithValue(context.Background(), log.ContextKey, logger)

	require.Error(t, rootCmd.ExecuteContext(ctx))
	require.Contains(t, out.String(), "DAEMON_NAME is not set")
}

func TestVersionCommand_CosmovisorOnly(t *testing.T) {
	prev := version
	t.Cleanup(func() { version = prev })

	cases := []struct {
		name      string
		injected  string
		args      []string
		wantExact string
	}{
		{
			name:      "text with ldflags version",
			injected:  "v1.8.0",
			args:      []string{"version", "--cosmovisor-only"},
			wantExact: "cosmovisor version: v1.8.0\n",
		},
		{
			name:      "json with ldflags version",
			injected:  "v1.8.0",
			args:      []string{"version", "--cosmovisor-only", "-o", "json"},
			wantExact: `{"cosmovisor_version":"v1.8.0"}` + "\n",
		},
		{
			name:     "fallback to build info when unset",
			injected: "",
			args:     []string{"version", "--cosmovisor-only"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			version = tc.injected

			rootCmd := NewRootCmd()
			rootCmd.SetArgs(tc.args)

			out := bytes.NewBufferString("")
			rootCmd.SetOut(out)
			rootCmd.SetErr(out)

			require.NoError(t, rootCmd.Execute())
			if tc.wantExact != "" {
				require.Equal(t, tc.wantExact, out.String())
			} else {
				require.True(t, bytes.HasPrefix(out.Bytes(), []byte("cosmovisor version: ")))
				require.NotEqual(t, "cosmovisor version: \n", out.String())
			}
		})
	}
}
