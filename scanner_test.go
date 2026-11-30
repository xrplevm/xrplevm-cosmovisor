package cosmovisor

import (
	"os"
	"path/filepath"
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"
)

func TestParseUpgradeInfoFile(t *testing.T) {
	cases := []struct {
		filename      string
		expectUpgrade upgradetypes.Plan
		disableRecase bool
		expectErr     string
	}{
		{
			filename:      "f1-good.json",
			disableRecase: false,
			expectUpgrade: upgradetypes.Plan{Name: "upgrade1", Info: "some info", Height: 123},
		},
		{
			filename:      "f2-normalized-name.json",
			disableRecase: false,
			expectUpgrade: upgradetypes.Plan{Name: "upgrade2", Info: "some info", Height: 125},
		},
		{
			filename:      "f2-normalized-name.json",
			disableRecase: true,
			expectUpgrade: upgradetypes.Plan{Name: "Upgrade2", Info: "some info", Height: 125},
		},
		{
			filename:      "f2-bad-type.json",
			disableRecase: false,
			expectUpgrade: upgradetypes.Plan{},
			expectErr:     "cannot unmarshal number into Go struct",
		},
		{
			filename:      "f2-bad-type-2.json",
			disableRecase: false,
			expectUpgrade: upgradetypes.Plan{},
			expectErr:     "height must be greater than 0: invalid request",
		},
		{
			filename:      "f3-empty.json",
			disableRecase: false,
			expectUpgrade: upgradetypes.Plan{},
			expectErr:     "empty upgrade-info.json in",
		},
		{
			filename:      "f4-empty-obj.json",
			disableRecase: false,
			expectUpgrade: upgradetypes.Plan{},
			expectErr:     "invalid upgrade-info.json content: name cannot be empty",
		},
		{
			filename:      "f5-partial-obj-1.json",
			disableRecase: false,
			expectUpgrade: upgradetypes.Plan{},
			expectErr:     "height must be greater than 0",
		},
		{
			filename:      "f5-partial-obj-2.json",
			disableRecase: false,
			expectUpgrade: upgradetypes.Plan{},
			expectErr:     "name cannot be empty: invalid request",
		},
		{
			filename:      "non-existent.json",
			disableRecase: false,
			expectUpgrade: upgradetypes.Plan{},
			expectErr:     "no such file or directory",
		},
	}

	for i := range cases {
		tc := cases[i]
		t.Run(tc.filename, func(t *testing.T) {
			require := require.New(t)
			ui, err := parseUpgradeInfoFile(filepath.Join(".", "testdata", "upgrade-files", tc.filename), tc.disableRecase)
			if tc.expectErr != "" {
				require.Error(err)
				require.Contains(err.Error(), tc.expectErr)
			} else {
				require.NoError(err)
				require.Equal(tc.expectUpgrade, ui)
			}
		})
	}
}

func TestFileWatcherDBBackend(t *testing.T) {
	home := t.TempDir()
	bin := filepath.Join(home, "dummyd")
	script := "#!/bin/sh\necho 'WARN deprecated flag' >&2\necho '\"pebbledb\"'\n"
	require.NoError(t, os.WriteFile(bin, []byte(script), 0o600))
	require.NoError(t, os.Chmod(bin, 0o700))

	fw := &fileWatcher{
		daemonHome: home,
		currentBin: bin,
	}
	got, err := fw.dbBackend()
	require.NoError(t, err)
	require.Equal(t, dbm.BackendType("pebbledb"), got)
}

func TestParseDBBackend(t *testing.T) {
	cases := []struct {
		name      string
		input     string
		expect    dbm.BackendType
		expectErr string
	}{
		{name: "quoted with newline", input: "\"goleveldb\"\n", expect: "goleveldb"},
		{name: "literal string", input: "'pebbledb'\n", expect: "pebbledb"},
		{name: "bare", input: "goleveldb\n", expect: "goleveldb"},
		{name: "surrounding whitespace", input: "  \"rocksdb\"  \r\n", expect: "rocksdb"},
		{name: "empty", input: "", expectErr: "empty db_backend value"},
		{name: "empty quoted", input: "\"\"\n", expectErr: "empty db_backend value"},
		{name: "extra output line", input: "\"goleveldb\"\nWARN extra line\n", expectErr: "db_backend output spans multiple lines"},
		{name: "unterminated quote", input: "\"goleveldb", expectErr: "decode quoted db_backend value"},
		{name: "invalid TOML escape", input: `"go\qleveldb"`, expectErr: "decode quoted db_backend value"},
		{name: "escaped newline", input: "\"go\\nleveldb\"", expectErr: "db_backend output spans multiple lines"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseDBBackend([]byte(tc.input))
			if tc.expectErr != "" {
				require.ErrorContains(t, err, tc.expectErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.expect, got)
		})
	}
}
