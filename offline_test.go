package cosmovisor

import (
	"cmp"
	"context"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	cmtstore "github.com/cometbft/cometbft/proto/tendermint/store"
	"github.com/cometbft/cometbft/store"
	"github.com/stretchr/testify/require"

	"cosmossdk.io/log/v2"
)

func TestLauncherOfflineHeight(t *testing.T) {
	absolute := t.TempDir()
	cases := []struct {
		name, config       string
		envDir, envBackend string
		command            string
		args               []string
		dir                string
		backend            dbm.BackendType
		height             int64
		expectErr          string
	}{
		{name: "defaults", dir: "data", backend: dbm.GoLevelDBBackend, height: 49},
		{
			name: "quoted Comet config", config: "db_backend = \"pebbledb\"\ndb_dir = 'node data'\n",
			dir: "node data", backend: dbm.PebbleDBBackend, height: 50,
		},
		{
			name: "environment overrides file", config: "db_backend = 'memdb'\ndb_dir = 'other'\n",
			envDir: absolute, envBackend: "goleveldb", dir: absolute, backend: dbm.GoLevelDBBackend, height: 49,
		},
		{
			name: "last flag overrides environment", envDir: "other", envBackend: "memdb",
			args: []string{"--db-dir=old", "--db_dir", "blocks", "--db_backend=pebbledb", "--app-db-backend", "goleveldb", "--", "--db_backend=memdb"},
			dir:  "blocks", backend: dbm.PebbleDBBackend, height: 49,
		},
		{
			name: "aliases and application option", envBackend: "memdb",
			args: []string{"--db-dir=alternate", "--db-backend", "goleveldb", "--app-db-backend=pebbledb"},
			dir:  "alternate", backend: dbm.GoLevelDBBackend, height: 49,
		},
		{name: "below upgrade height", dir: "data", backend: dbm.GoLevelDBBackend, height: 48, expectErr: "exit status 1"},
		{name: "status command", command: "status", dir: "data", backend: dbm.GoLevelDBBackend, height: 49, expectErr: "exit status 1"},
		{name: "missing store", expectErr: "blockstore.db"},
		{name: "missing directory", args: []string{"--db_dir=absent", "--db_backend", "pebbledb"}, expectErr: "absent"},
		{name: "unsupported backend", args: []string{"--db_backend", "memdb"}, expectErr: "memdb"},
		{name: "malformed config", config: `db_backend = "unterminated`, expectErr: "config.toml"},
		{name: "missing flag value", args: []string{"--db_dir"}, expectErr: "db_dir"},
		{name: "home directory", config: `db_dir = ""`, backend: dbm.GoLevelDBBackend, height: 49},
		{name: "home directory flag", args: []string{"--db_dir="}, backend: dbm.GoLevelDBBackend, height: 49},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("EXRPD_DB_DIR", tc.envDir)
			t.Setenv("EXRPD_DB_BACKEND", tc.envBackend)
			home := t.TempDir()
			cfg := &Config{Home: home, Name: "exrpd", PollInterval: time.Hour, UnsafeSkipBackup: true}
			for _, bin := range []string{cfg.GenesisBin(), cfg.UpgradeBin("chain2")} {
				require.NoError(t, os.MkdirAll(filepath.Dir(bin), 0o755))
				require.NoError(t, os.WriteFile(bin, []byte("#!/bin/sh\n[ \"$1\" = pre-upgrade ]\n"), 0o600))
				require.NoError(t, os.Chmod(bin, 0o700))
			}
			require.NoError(t, os.MkdirAll(filepath.Join(home, "data"), 0o755))
			require.NoError(t, os.WriteFile(cfg.UpgradeInfoFilePath(), []byte(`{"name":"chain2","height":49}`), 0o600))
			if tc.config != "" {
				require.NoError(t, os.Mkdir(filepath.Join(home, "config"), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(home, "config", "config.toml"), []byte(tc.config), 0o600))
			}
			if tc.backend != "" {
				dir := tc.dir
				if !filepath.IsAbs(dir) {
					dir = filepath.Join(home, dir)
				}
				seedBlockStore(t, dir, tc.backend, tc.height)
				lock := filepath.Join(dir, "blockstore.db", "LOCK")
				require.NoError(t, os.Chtimes(lock, time.Unix(1, 0), time.Unix(1, 0)))
				require.NoError(t, os.Chmod(lock, 0o444))
			}

			launcher, err := NewLauncher(log.NewTestLogger(t), cfg)
			require.NoError(t, err)
			before := snapshotStore(t, home, absolute)
			ready, err := launcher.RunContext(t.Context(), append([]string{cmp.Or(tc.command, "start")}, tc.args...), nil, nil, nil)
			require.Equal(t, before, snapshotStore(t, home, absolute))
			if tc.expectErr != "" {
				require.False(t, ready)
				require.ErrorContains(t, err, tc.expectErr)
				var exitErr *exec.ExitError
				require.ErrorAs(t, err, &exitErr)
				return
			}
			require.NoError(t, err)
			require.True(t, ready)
		})
	}
}

func TestWaitForUpgradeOrExitUsesChildBlockStore(t *testing.T) {
	cfg := &Config{Home: t.TempDir(), Name: "exrpd", PollInterval: time.Hour}
	require.NoError(t, os.MkdirAll(filepath.Dir(cfg.GenesisBin()), 0o755))
	bin := filepath.Join(cfg.Home, "exrpd-11")
	require.NoError(t, os.WriteFile(bin, []byte("#!/bin/sh\nexit 7\n"), 0o600))
	require.NoError(t, os.Chmod(bin, 0o700))
	require.NoError(t, os.Symlink(bin, cfg.GenesisBin()))
	t.Chdir(filepath.Dir(cfg.GenesisBin()))
	seedBlockStore(t, filepath.Join(cfg.Home, "data"), dbm.GoLevelDBBackend, 55)
	seedBlockStore(t, filepath.Join(cfg.Home, "blocks"), dbm.GoLevelDBBackend, 48)
	require.NoError(t, os.WriteFile(cfg.UpgradeInfoFilePath(), []byte(`{"name":"chain2","height":49}`), 0o600))

	for _, tc := range []struct {
		name string
		cmd  *exec.Cmd
		env  []string
	}{
		{name: "linked executable", cmd: exec.Command("./exrpd", "start"), env: []string{"EXRPD_11_DB_DIR=blocks"}},
		{name: "flags override environment", cmd: exec.Command("./exrpd", "start", "--db_dir", "blocks"), env: []string{"EXRPD_11_DB_DIR=data"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			launcher, err := NewLauncher(log.NewTestLogger(t), cfg)
			require.NoError(t, err)
			tc.cmd.Env = tc.env
			require.NoError(t, tc.cmd.Start())
			ready, err := launcher.WaitForUpgradeOrExit(tc.cmd)
			require.False(t, ready)
			require.EqualError(t, err, "exit status 7")
		})
	}
}

func seedBlockStore(t *testing.T, dir string, backend dbm.BackendType, height int64) {
	t.Helper()
	db, err := dbm.NewDB("blockstore", backend, dir)
	require.NoError(t, err)
	batch := db.NewBatch()
	store.SaveBlockStoreStateBatch(&cmtstore.BlockStoreState{Base: 1, Height: height}, batch)
	require.NoError(t, batch.WriteSync())
	require.NoError(t, batch.Close())
	require.NoError(t, db.Close())
}

func snapshotStore(t *testing.T, roots ...string) map[string]string {
	t.Helper()
	files := make(map[string]string)
	for _, dir := range roots {
		root, err := os.OpenRoot(dir)
		require.NoError(t, err)
		require.NoError(t, fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if path == "cosmovisor" {
				return fs.SkipDir
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			var data []byte
			if info.Mode().IsRegular() {
				data, err = root.ReadFile(path)
			}
			files[filepath.Join(dir, path)] = fmt.Sprintf("%s %v %x", info.Mode(), info.ModTime(), sha256.Sum256(data))
			return err
		}))
		require.NoError(t, root.Close())
	}
	return files
}

func TestFileWatcherOfflineHeightMissingLock(t *testing.T) {
	for _, backend := range []string{"goleveldb", "pebbledb"} {
		t.Run(backend, func(t *testing.T) {
			home := t.TempDir()
			dir := filepath.Join(home, "data", "blockstore.db")
			require.NoError(t, os.MkdirAll(dir, 0o755))
			fw := &fileWatcher{daemonHome: home, appArgs: []string{"--db_backend", backend}}
			_, err := fw.offlineHeight(t.Context())
			require.ErrorContains(t, err, "LOCK")
			require.NoFileExists(t, filepath.Join(dir, "LOCK"))
		})
	}
}

func TestFileWatcherOfflineHeightTwoJournals(t *testing.T) {
	home := t.TempDir()
	seedBlockStore(t, filepath.Join(home, "data"), dbm.GoLevelDBBackend, 49)
	// A crash during a flush leaves the old journal and the new one.
	require.NoError(t, os.WriteFile(filepath.Join(home, "data", "blockstore.db", "999999.log"), nil, 0o600))

	fw := &fileWatcher{daemonHome: home}
	height, err := fw.offlineHeight(t.Context())
	require.NoError(t, err)
	require.Equal(t, int64(49), height)
}

func TestFileWatcherOfflineHeightInvalidState(t *testing.T) {
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{name: "missing"},
		{name: "malformed", data: []byte{0xff}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			db, err := dbm.NewDB("blockstore", dbm.GoLevelDBBackend, filepath.Join(home, "data"))
			require.NoError(t, err)
			if tc.data != nil {
				require.NoError(t, db.SetSync([]byte("blockStore"), tc.data))
			}
			require.NoError(t, db.Close())

			fw := &fileWatcher{daemonHome: home}
			before := snapshotStore(t, home)
			_, err = fw.offlineHeight(t.Context())
			require.ErrorContains(t, err, "blockStore")
			require.Equal(t, before, snapshotStore(t, home))
		})
	}
}

func TestFileWatcherOfflineHeightCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	fw := &fileWatcher{daemonHome: t.TempDir()}
	_, err := fw.offlineHeight(ctx)
	require.ErrorIs(t, err, context.Canceled)
}
