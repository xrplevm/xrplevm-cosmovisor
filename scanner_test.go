package cosmovisor

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"cosmossdk.io/log/v2"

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

func TestFileWatcherSkipUpgradeStopRace(t *testing.T) {
	upgradeFile := filepath.Join(t.TempDir(), "upgrade-info.json")
	require.NoError(t, os.WriteFile(upgradeFile, []byte(`{"name":"chain2","height":49}`), 0o600))

	for range 20 {
		fw := &fileWatcher{
			filename: upgradeFile,
			interval: time.Millisecond,
			appArgs:  []string{"--unsafe-skip-upgrades", "49"},
			cancel:   make(chan bool),
			ticker:   time.NewTicker(time.Millisecond),
		}
		fw.MonitorUpdate(upgradetypes.Plan{})
		time.Sleep(2 * time.Millisecond)
		fw.Stop()
		require.False(t, fw.CheckUpdate(upgradetypes.Plan{}))
	}
}

func TestFileWatcherStatusHeightCancelsOnStop(t *testing.T) {
	home := t.TempDir()
	bin := filepath.Join(home, "dummyd")
	started := filepath.Join(home, "started")
	script := fmt.Sprintf("#!/bin/sh\ntouch %q\nexec sleep 60\n", started)
	require.NoError(t, os.WriteFile(bin, []byte(script), 0o600))
	require.NoError(t, os.Chmod(bin, 0o700))

	fw := &fileWatcher{
		daemonHome: home,
		currentBin: bin,
		interval:   time.Hour,
		cancel:     make(chan bool),
		ticker:     time.NewTicker(time.Hour),
	}
	fw.MonitorUpdate(upgradetypes.Plan{})

	errCh := make(chan error, 1)
	go func() {
		_, err := fw.statusHeight()
		errCh <- err
	}()

	require.Eventually(t, func() bool {
		_, err := os.Stat(started)
		return err == nil
	}, 5*time.Second, 5*time.Millisecond)

	start := time.Now()
	fw.Stop()

	select {
	case err := <-errCh:
		require.Error(t, err)
		require.Less(t, time.Since(start), 2*time.Second)
	case <-time.After(2 * time.Second):
		require.FailNow(t, "statusHeight did not cancel when Stop() was called")
	}
}

func TestFileWatcherStatusHeightTimesOut(t *testing.T) {
	orig := statusProbeTimeout
	statusProbeTimeout = 100 * time.Millisecond
	t.Cleanup(func() { statusProbeTimeout = orig })

	home := t.TempDir()
	bin := filepath.Join(home, "dummyd")
	require.NoError(t, os.WriteFile(bin, []byte("#!/bin/sh\nexec sleep 60\n"), 0o600))
	require.NoError(t, os.Chmod(bin, 0o700))

	fw := &fileWatcher{
		daemonHome: home,
		currentBin: bin,
		cancel:     make(chan bool),
	}

	start := time.Now()
	_, err := fw.statusHeight()
	require.Error(t, err)
	require.Less(t, time.Since(start), 2*time.Second)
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
		interval:   time.Hour,
		cancel:     make(chan bool),
		ticker:     time.NewTicker(time.Hour),
	}
	fw.MonitorUpdate(upgradetypes.Plan{})
	fw.Stop()

	got, err := fw.dbBackend()
	require.NoError(t, err)
	require.Equal(t, dbm.BackendType("pebbledb"), got)
}

func TestFileWatcherOnlineCheckAbortsWhenStopped(t *testing.T) {
	upgradeFile := filepath.Join(t.TempDir(), "upgrade-info.json")
	require.NoError(t, os.WriteFile(upgradeFile, []byte(`{"name":"chain2","height":49}`), 0o600))

	fw := &fileWatcher{
		filename: upgradeFile,
		interval: time.Hour,
		cancel:   make(chan bool),
		ticker:   time.NewTicker(time.Hour),
	}
	fw.MonitorUpdate(upgradetypes.Plan{})
	fw.Stop()

	require.False(t, fw.checkUpdate(upgradetypes.Plan{}, false))
	require.False(t, fw.needsUpdate)
	require.True(t, fw.CheckUpdate(upgradetypes.Plan{}))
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

func TestFileWatcherPartialUpgradeInfoDoesNotPanic(t *testing.T) {
	upgradeFile := filepath.Join(t.TempDir(), "upgrade-info.json")
	require.NoError(t, os.WriteFile(upgradeFile, []byte(`{"name":"chain2"`), 0o600))

	fw := &fileWatcher{
		filename: upgradeFile,
		interval: time.Millisecond,
		cancel:   make(chan bool),
		ticker:   time.NewTicker(time.Millisecond),
	}
	defer fw.ticker.Stop()

	require.NotPanics(t, func() {
		require.False(t, fw.CheckUpdate(upgradetypes.Plan{}))
	})

	require.NoError(t, os.WriteFile(upgradeFile, []byte(`{"name":"chain2","height":49}`), 0o600))
	future := time.Now().Add(time.Second)
	require.NoError(t, os.Chtimes(upgradeFile, future, future))
	require.True(t, fw.CheckUpdate(upgradetypes.Plan{}))
	require.Equal(t, "chain2", fw.currentInfo.Name)
}

func TestWaitForUpgradeOrExitAwaitsKilledProcess(t *testing.T) {
	home := t.TempDir()
	genBin := filepath.Join(home, "cosmovisor", "genesis", "bin", "dummyd")
	require.NoError(t, os.MkdirAll(filepath.Dir(genBin), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(home, "data"), 0o755))
	require.NoError(t, os.WriteFile(genBin, []byte("#!/bin/sh\nexec sleep 30\n"), 0o600))
	require.NoError(t, os.Chmod(genBin, 0o700))

	cfg := &Config{
		Home:             home,
		Name:             "dummyd",
		PollInterval:     10 * time.Millisecond,
		UnsafeSkipBackup: true,
	}
	t.Chdir(cfg.Root())

	launcher, err := NewLauncher(log.NewTestLogger(t), cfg)
	require.NoError(t, err)

	cmd := exec.Command(genBin)
	require.NoError(t, cmd.Start())

	require.NoError(t, os.WriteFile(cfg.UpgradeInfoFilePath(), []byte(`{"name":"chain2","height":10}`), 0o600))

	needsUpdate, err := launcher.WaitForUpgradeOrExit(cmd)
	require.NoError(t, err)
	require.True(t, needsUpdate)
	require.NotNil(t, cmd.ProcessState, "WaitForUpgradeOrExit must wait for killed child to exit")
	require.True(t, launcher.fw.IsStop(), "fileWatcher must be stopped after upgrade trigger")
}

func TestFileWatcherStatusIgnoresStderr(t *testing.T) {
	home := t.TempDir()
	bin := filepath.Join(home, "dummyd")
	script := "#!/bin/sh\necho 'WARN deprecated flag' >&2\necho '{\"sync_info\":{\"latest_block_height\":\"42\"}}'\n"
	require.NoError(t, os.WriteFile(bin, []byte(script), 0o600))
	require.NoError(t, os.Chmod(bin, 0o700))

	fw := &fileWatcher{
		daemonHome: home,
		currentBin: bin,
		cancel:     make(chan bool),
	}
	height, err := fw.statusHeight()
	require.NoError(t, err)
	require.Equal(t, int64(42), height)
}

func TestLauncherRefreshesWatcherCurrentBinAfterUpgrade(t *testing.T) {
	home := t.TempDir()
	genBin := filepath.Join(home, "cosmovisor", "genesis", "bin", "dummyd")
	upBin := filepath.Join(home, "cosmovisor", "upgrades", "chain2", "bin", "dummyd")
	require.NoError(t, os.MkdirAll(filepath.Dir(genBin), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Dir(upBin), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(home, "data"), 0o755))
	require.NoError(t, os.WriteFile(genBin, []byte("#!/bin/sh\nexit 0\n"), 0o600))
	require.NoError(t, os.Chmod(genBin, 0o700))
	require.NoError(t, os.WriteFile(upBin, []byte("#!/bin/sh\nexit 0\n"), 0o600))
	require.NoError(t, os.Chmod(upBin, 0o700))

	cfg := &Config{
		Home:             home,
		Name:             "dummyd",
		PollInterval:     15 * time.Millisecond,
		UnsafeSkipBackup: true,
	}
	t.Chdir(cfg.Root())

	launcher, err := NewLauncher(log.NewTestLogger(t), cfg)
	require.NoError(t, err)
	require.NoError(t, cfg.SetCurrentUpgrade(upgradetypes.Plan{Name: "chain2", Height: 10}))

	doUpgrade, err := launcher.Run(nil, nil, nil, nil)
	require.NoError(t, err)
	require.False(t, doUpgrade)

	wantBin, err := filepath.EvalSymlinks(upBin)
	require.NoError(t, err)
	require.Equal(t, wantBin, launcher.fw.currentBin)
}
