package cosmovisor

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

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
		ready, err := fw.checkUpdate(t.Context(), upgradetypes.Plan{}, true)
		require.NoError(t, err)
		require.False(t, ready)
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

func TestFileWatcherWarnsWhenStatusKeepsFailing(t *testing.T) {
	origTimeout, origInterval := statusProbeTimeout, warnInterval
	statusProbeTimeout, warnInterval = 20*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() { statusProbeTimeout, warnInterval = origTimeout, origInterval })

	cfg := &Config{Home: t.TempDir(), Name: "dummyd", PollInterval: 10 * time.Millisecond}
	require.NoError(t, os.MkdirAll(filepath.Join(cfg.Home, "data"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Dir(cfg.GenesisBin()), 0o755))
	require.NoError(t, os.WriteFile(cfg.GenesisBin(), []byte("#!/bin/sh\nexec sleep 60\n"), 0o600))
	require.NoError(t, os.Chmod(cfg.GenesisBin(), 0o700))
	require.NoError(t, os.WriteFile(cfg.UpgradeInfoFilePath(), []byte(`{"name":"chain2","height":49}`), 0o600))

	var logs bytes.Buffer
	launcher, err := NewLauncher(log.NewLogger(&logs), cfg)
	require.NoError(t, err)
	launcher.fw.MonitorUpdate(upgradetypes.Plan{})
	time.Sleep(time.Second)
	launcher.fw.Stop()
	warnings := strings.Count(logs.String(), "cannot get the block height")
	require.Positive(t, warnings)
	require.LessOrEqual(t, warnings, 3)
	require.Contains(t, logs.String(), context.DeadlineExceeded.Error())
}

// WriteHeightDaemon serves status at a fixed height and runs command for other arguments.
func WriteHeightDaemon(t *testing.T, bin string, height int, command string) {
	t.Helper()
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = status ]; then
    echo '{"sync_info":{"latest_block_height":"%d"}}'
    exit 0
fi
exec %s
`, height, command)
	require.NoError(t, os.WriteFile(bin, []byte(script), 0o600))
	require.NoError(t, os.Chmod(bin, 0o700))
}

func TestFileWatcherOnlineWaitsForPlanHeight(t *testing.T) {
	home := t.TempDir()
	fw := &fileWatcher{
		daemonHome: home,
		filename:   filepath.Join(home, "upgrade-info.json"),
		currentBin: filepath.Join(home, "dummyd"),
	}
	require.NoError(t, os.WriteFile(fw.filename, []byte(`{"name":"chain2","height":49}`), 0o600))

	WriteHeightDaemon(t, fw.currentBin, 48, "sleep 30")
	ready, err := fw.checkUpdate(t.Context(), upgradetypes.Plan{}, false)
	require.NoError(t, err)
	require.False(t, ready, "upgrade at 49 must wait while the daemon is at 48")

	WriteHeightDaemon(t, fw.currentBin, 49, "sleep 30")
	ready, err = fw.checkUpdate(t.Context(), upgradetypes.Plan{}, false)
	require.NoError(t, err)
	require.True(t, ready)
}

func TestFileWatcherOnlineCheckAbortsWhenStopped(t *testing.T) {
	home := t.TempDir()
	seedBlockStore(t, filepath.Join(home, "data"), "goleveldb", 49)
	upgradeFile := filepath.Join(home, "upgrade-info.json")
	require.NoError(t, os.WriteFile(upgradeFile, []byte(`{"name":"chain2","height":49}`), 0o600))

	fw := &fileWatcher{
		daemonHome: home,
		filename:   upgradeFile,
		interval:   time.Hour,
		cancel:     make(chan bool),
		ticker:     time.NewTicker(time.Hour),
	}
	fw.MonitorUpdate(upgradetypes.Plan{})
	fw.Stop()

	ready, err := fw.checkUpdate(t.Context(), upgradetypes.Plan{}, false)
	require.NoError(t, err)
	require.False(t, ready)
	require.False(t, fw.needsUpdate)

	ready, err = fw.checkUpdate(t.Context(), upgradetypes.Plan{}, true)
	require.NoError(t, err)
	require.True(t, ready)
}

func TestFileWatcherOfflineIgnoresAppliedPlan(t *testing.T) {
	home := t.TempDir()
	file := filepath.Join(home, "upgrade-info.json")
	require.NoError(t, os.WriteFile(file, []byte(`{"name":"chain2","height":49}`), 0o600))

	fw := &fileWatcher{daemonHome: home, filename: file}
	current := upgradetypes.Plan{Name: "chain2", Height: 49}
	ready, err := fw.checkUpdate(t.Context(), current, true)
	require.NoError(t, err)
	require.False(t, ready)
}

func TestFileWatcherAcceptsEarlierReplacementPlan(t *testing.T) {
	home := t.TempDir()
	seedBlockStore(t, filepath.Join(home, "data"), "goleveldb", 200)
	file := filepath.Join(home, "upgrade-info.json")
	require.NoError(t, os.WriteFile(file, []byte(`{"name":"v2","height":300}`), 0o600))
	earlier := time.Unix(1, 0)
	require.NoError(t, os.Chtimes(file, earlier, earlier))

	fw := &fileWatcher{daemonHome: home, filename: file}
	current := upgradetypes.Plan{Name: "v2", Height: 100}
	ready, err := fw.checkUpdate(t.Context(), current, true)
	require.NoError(t, err)
	require.False(t, ready)

	require.NoError(t, os.WriteFile(file, []byte(`{"name":"v3","height":200}`), 0o600))
	ready, err = fw.checkUpdate(t.Context(), current, true)
	require.NoError(t, err)
	require.True(t, ready)
	require.Equal(t, "v3", fw.currentInfo.Name)
}

func TestFileWatcherPartialUpgradeInfoDoesNotPanic(t *testing.T) {
	upgradeFile := filepath.Join(t.TempDir(), "upgrade-info.json")
	require.NoError(t, os.WriteFile(upgradeFile, []byte(`{"name":"chain2"`), 0o600))

	fw := &fileWatcher{
		filename:   upgradeFile,
		currentBin: filepath.Join(filepath.Dir(upgradeFile), "dummyd"),
		interval:   time.Millisecond,
		cancel:     make(chan bool),
		ticker:     time.NewTicker(time.Millisecond),
	}
	WriteHeightDaemon(t, fw.currentBin, 49, "sleep 30")
	defer fw.ticker.Stop()

	require.NotPanics(t, func() {
		ready, err := fw.checkUpdate(t.Context(), upgradetypes.Plan{}, false)
		require.NoError(t, err)
		require.False(t, ready)
	})

	require.NoError(t, os.WriteFile(upgradeFile, []byte(`{"name":"chain2","height":49}`), 0o600))
	future := time.Now().Add(time.Second)
	require.NoError(t, os.Chtimes(upgradeFile, future, future))
	readyToUpgrade, err := fw.checkUpdate(t.Context(), upgradetypes.Plan{}, false)
	require.NoError(t, err)
	require.True(t, readyToUpgrade)
	require.Equal(t, "chain2", fw.currentInfo.Name)
}

func TestFileWatcherEmptyUpgradeInfoRetry(t *testing.T) {
	upgradeFile := filepath.Join(t.TempDir(), "upgrade-info.json")
	require.NoError(t, os.WriteFile(upgradeFile, nil, 0o600))

	fw := &fileWatcher{
		filename:   upgradeFile,
		currentBin: filepath.Join(filepath.Dir(upgradeFile), "dummyd"),
		interval:   time.Millisecond,
		cancel:     make(chan bool),
		ticker:     time.NewTicker(time.Millisecond),
	}
	WriteHeightDaemon(t, fw.currentBin, 49, "sleep 30")
	defer fw.ticker.Stop()

	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		close(ready)
		time.Sleep(2 * time.Millisecond)
		done <- os.WriteFile(upgradeFile, []byte(`{"name":"chain2","height":49}`), 0o600)
	}()
	<-ready

	readyToUpgrade, err := fw.checkUpdate(t.Context(), upgradetypes.Plan{}, false)
	require.NoError(t, err)
	require.True(t, readyToUpgrade)
	require.NoError(t, <-done)
	require.Equal(t, "chain2", fw.currentInfo.Name)
}

func TestFileWatcherPlanPermissions(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	cfg := &Config{Home: t.TempDir(), Name: "dummyd", PollInterval: time.Hour}
	file := cfg.UpgradeInfoFilePath()
	dir := filepath.Dir(file)
	require.NoError(t, os.Mkdir(dir, 0o700))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	require.NoError(t, os.MkdirAll(filepath.Dir(cfg.GenesisBin()), 0o755))
	WriteHeightDaemon(t, cfg.GenesisBin(), 49, "sleep 30")
	require.NoError(t, os.WriteFile(file, []byte(`{"name":"chain1","height":48}`), 0o600))
	require.NoError(t, os.Chtimes(file, time.Unix(1, 0), time.Unix(1, 0)))

	var logs bytes.Buffer
	launcher, err := NewLauncher(log.NewLogger(&logs), cfg)
	require.NoError(t, err)
	fw := launcher.fw
	defer fw.ticker.Stop()
	current := upgradetypes.Plan{Name: "chain1", Height: 48}
	for i, path := range []string{dir, file} {
		// Read the applied plan before each denial, even when its mtime is cached.
		ready, err := fw.checkUpdate(t.Context(), current, false)
		require.NoError(t, err)
		require.False(t, ready)
		if path == file {
			require.NoError(t, os.WriteFile(file, []byte(`{"name":"chain2","height":49}`), 0o600))
		}
		require.NoError(t, os.Chmod(path, 0))
		for range 3 {
			ready, err := fw.checkUpdate(t.Context(), current, false)
			require.NoError(t, err)
			require.False(t, ready)
		}
		require.Equal(t, i+1, strings.Count(logs.String(), "cannot read upgrade plan"))
		require.Contains(t, logs.String(), file)
		_, err = fw.checkUpdate(t.Context(), current, true)
		require.ErrorIs(t, err, os.ErrPermission)
		if path == dir {
			require.NoError(t, os.Chmod(dir, 0o700))
		}
	}
	require.NoError(t, os.Chmod(file, 0o600))
	ready, err := fw.checkUpdate(t.Context(), current, false)
	require.NoError(t, err)
	require.True(t, ready)
}

func TestFileWatcherWarnsAboutInvalidPlan(t *testing.T) {
	cfg := &Config{Home: t.TempDir(), Name: "dummyd", PollInterval: time.Hour}
	file := cfg.UpgradeInfoFilePath()
	require.NoError(t, os.Mkdir(filepath.Dir(file), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Dir(cfg.GenesisBin()), 0o755))
	WriteHeightDaemon(t, cfg.GenesisBin(), 49, "sleep 30")
	require.NoError(t, os.WriteFile(file, []byte(`{"name":"chain2","height":"49"}`), 0o600))

	var logs bytes.Buffer
	launcher, err := NewLauncher(log.NewLogger(&logs), cfg)
	require.NoError(t, err)
	fw := launcher.fw
	defer fw.ticker.Stop()
	// The first poll can read a partial write, and later polls must not repeat the warning.
	for _, warnings := range []int{0, 1, 1} {
		ready, err := fw.checkUpdate(t.Context(), upgradetypes.Plan{}, false)
		require.NoError(t, err)
		require.False(t, ready)
		require.Equal(t, warnings, strings.Count(logs.String(), "invalid upgrade plan"))
	}
	_, err = fw.checkUpdate(t.Context(), upgradetypes.Plan{}, true)
	require.ErrorContains(t, err, "cannot unmarshal")

	require.NoError(t, os.WriteFile(file, []byte(`{"name":"chain2","height":49}`), 0o600))
	ready, err := fw.checkUpdate(t.Context(), upgradetypes.Plan{}, false)
	require.NoError(t, err)
	require.True(t, ready)
}

func TestFileWatcherStatErrorDoesNotPanic(t *testing.T) {
	notADir := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(notADir, []byte("x"), 0o600))

	fw := &fileWatcher{
		filename: filepath.Join(notADir, "upgrade-info.json"),
		interval: time.Millisecond,
		cancel:   make(chan bool),
		ticker:   time.NewTicker(time.Millisecond),
	}
	defer fw.ticker.Stop()

	require.NotPanics(t, func() {
		ready, err := fw.checkUpdate(t.Context(), upgradetypes.Plan{}, false)
		require.NoError(t, err)
		require.False(t, ready)
	})
}

func TestWaitForUpgradeOrExitAwaitsKilledProcess(t *testing.T) {
	home := t.TempDir()
	genBin := filepath.Join(home, "cosmovisor", "genesis", "bin", "dummyd")
	require.NoError(t, os.MkdirAll(filepath.Dir(genBin), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(home, "data"), 0o755))
	WriteHeightDaemon(t, genBin, 10, "sleep 30")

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

func TestLauncherStopsIfAppliedUpgradeIsUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	home := t.TempDir()
	cfg := &Config{Home: home, Name: "dummyd", PollInterval: 15 * time.Millisecond, UnsafeSkipBackup: true}
	upBin := cfg.UpgradeBin("chain2")
	require.NoError(t, os.MkdirAll(filepath.Dir(upBin), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(home, "data"), 0o755))
	started := filepath.Join(home, "started")
	require.NoError(t, os.WriteFile(upBin, fmt.Appendf(nil, "#!/bin/sh\ntouch %q\n", started), 0o600))
	require.NoError(t, os.Chmod(upBin, 0o700))
	require.NoError(t, cfg.SetCurrentUpgrade(upgradetypes.Plan{Name: "chain2", Height: 10}))
	applied := filepath.Join(cfg.UpgradeDir("chain2"), upgradetypes.UpgradeInfoFilename)
	info, err := os.Stat(applied)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o644), info.Mode().Perm())

	// Another user wrote the file with an older version.
	require.NoError(t, os.Chmod(applied, 0))
	cfg.currentUpgrade = upgradetypes.Plan{}
	launcher, err := NewLauncher(log.NewTestLogger(t), cfg)
	require.NoError(t, err)
	doUpgrade, err := launcher.Run([]string{"start"}, nil, nil, nil)
	require.ErrorIs(t, err, os.ErrPermission)
	require.ErrorContains(t, err, "applied upgrade")
	require.False(t, doUpgrade)
	require.NoFileExists(t, started)
}

func TestLauncherUsesPlanRewrittenByDaemon(t *testing.T) {
	home := t.TempDir()
	genBin := filepath.Join(home, "cosmovisor", "genesis", "bin", "dummyd")
	release := filepath.Join(t.TempDir(), "dummyd")
	require.NoError(t, os.MkdirAll(filepath.Dir(genBin), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(home, "data"), 0o755))
	require.NoError(t, os.WriteFile(release, []byte("#!/bin/sh\nexit 0\n"), 0o600))

	cfg := &Config{
		Home:                  home,
		Name:                  "dummyd",
		PollInterval:          15 * time.Millisecond,
		AllowDownloadBinaries: true,
		DataBackupPath:        t.TempDir(),
	}
	t.Chdir(cfg.Root())
	require.NoError(t, os.WriteFile(cfg.UpgradeInfoFilePath(), []byte(`{"name":"chain2","height":10}`), 0o600))
	info := fmt.Sprintf(`{"binaries":{"any":"file://%s"}}`, release)
	chainPlan := fmt.Sprintf(`{"name":"chain2","height":10,"info":%q}`, info)
	// The chain writes its own plan after the watcher reads the manual plan.
	script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = status ]; then\n    echo '%s' > %q\n    echo '{\"sync_info\":{\"latest_block_height\":\"10\"}}'\n    exit 0\nfi\nexec sleep 30\n", chainPlan, cfg.UpgradeInfoFilePath())
	require.NoError(t, os.WriteFile(genBin, []byte(script), 0o600))
	require.NoError(t, os.Chmod(genBin, 0o700))

	launcher, err := NewLauncher(log.NewTestLogger(t), cfg)
	require.NoError(t, err)
	doUpgrade, err := launcher.Run([]string{"start"}, nil, nil, nil)
	require.NoError(t, err)
	require.True(t, doUpgrade)
	applied, err := cfg.UpgradeInfo()
	require.NoError(t, err)
	require.Equal(t, info, applied.Info)
}

func TestWaitForUpgradeOrExitSkipsCheckUpdateOnCancel(t *testing.T) {
	home := t.TempDir()
	genBin := filepath.Join(home, "cosmovisor", "genesis", "bin", "dummyd")
	require.NoError(t, os.MkdirAll(filepath.Dir(genBin), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(home, "data"), 0o755))
	require.NoError(t, os.WriteFile(genBin, []byte("#!/bin/sh\nexit 1\n"), 0o600))
	require.NoError(t, os.Chmod(genBin, 0o700))

	cfg := &Config{
		Home:             home,
		Name:             "dummyd",
		PollInterval:     time.Hour,
		UnsafeSkipBackup: true,
	}
	t.Chdir(cfg.Root())

	launcher, err := NewLauncher(log.NewTestLogger(t), cfg)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(cfg.UpgradeInfoFilePath(), []byte(`{"name":"chain2","height":10}`), 0o600))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	cmd := exec.Command(genBin)
	require.NoError(t, cmd.Start())

	needsUpdate, err := launcher.waitForUpgradeOrExit(ctx, cmd)
	require.EqualError(t, err, "exit status 1")
	require.False(t, needsUpdate)
	require.False(t, launcher.fw.needsUpdate)
}

func TestUniqueBackupDirErrorDoesNotHang(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory execute permissions")
	}
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o600))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	done := make(chan error, 1)
	go func() {
		_, err := uniqueBackupDir(dir, time.Now())
		done <- err
	}()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(2 * time.Second):
		require.FailNow(t, "uniqueBackupDir hung on unsearchable directory")
	}
}

// Observe progress synchronously, even if the filesystem clones each chunk instantly.
type backupProgressContext struct {
	context.Context
	check func()
}

func (c backupProgressContext) Err() error {
	c.check()
	return c.Context.Err()
}

func TestDoBackupReplacedFile(t *testing.T) {
	for _, replacement := range []string{"new", "longer replacement"} {
		t.Run(replacement, func(t *testing.T) {
			cfg := &Config{Home: t.TempDir(), DataBackupPath: t.TempDir()}
			require.NoError(t, os.MkdirAll(cfg.Root(), 0o755))
			data := filepath.Join(cfg.Home, "data")
			require.NoError(t, os.Mkdir(data, 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(data, "first"), []byte("first"), 0o600))
			last := filepath.Join(data, "last")
			require.NoError(t, os.WriteFile(last, []byte("original"), 0o600))

			replaced := false
			ctx := backupProgressContext{Context: t.Context(), check: func() {
				first, err := filepath.Glob(filepath.Join(cfg.DataBackupPath, backupTempDirPrefix+"*", "first"))
				require.NoError(t, err)
				if !replaced && len(first) != 0 {
					require.NoError(t, AtomicWriteFile(last, []byte(replacement), 0o600))
					replaced = true
				}
			}}
			launcher := Launcher{logger: log.NewTestLogger(t), cfg: cfg, fw: &fileWatcher{}}
			require.NoError(t, launcher.doBackup(ctx))
			files, err := filepath.Glob(filepath.Join(cfg.DataBackupPath, "data-backup-*", "last"))
			require.NoError(t, err)
			require.Len(t, files, 1)
			got, err := os.ReadFile(files[0])
			require.NoError(t, err)
			require.Equal(t, replacement, string(got))
		})
	}
}

func TestDoBackupKeepsConcurrentTempDir(t *testing.T) {
	cfg := &Config{Home: t.TempDir(), DataBackupPath: t.TempDir()}
	require.NoError(t, os.MkdirAll(cfg.Root(), 0o755))
	data := filepath.Join(cfg.Home, "data")
	require.NoError(t, os.Mkdir(data, 0o700))
	for _, name := range []string{"first", "last"} {
		require.NoError(t, os.WriteFile(filepath.Join(data, name), []byte(name), 0o600))
	}

	cleaned := false
	ctx := backupProgressContext{Context: t.Context(), check: func() {
		first, err := filepath.Glob(filepath.Join(cfg.DataBackupPath, backupTempDirPrefix+"*", "first"))
		require.NoError(t, err)
		if !cleaned && len(first) != 0 {
			// Another node that shares the directory starts its backup.
			require.NoError(t, removeStaleTempDirs(cfg.DataBackupPath, backupTempDirPrefix))
			cleaned = true
		}
	}}
	launcher := Launcher{logger: log.NewTestLogger(t), cfg: cfg, fw: &fileWatcher{}}
	require.NoError(t, launcher.doBackup(ctx))
	require.True(t, cleaned)
	files, err := filepath.Glob(filepath.Join(cfg.DataBackupPath, "data-backup-*", "*"))
	require.NoError(t, err)
	require.Len(t, files, 2)
}

func TestDoBackupConcurrentSharedDir(t *testing.T) {
	shared := t.TempDir()
	plan := upgradetypes.Plan{Name: "chain2", Height: 49}
	launchers := make([]Launcher, 8)
	errs := make(chan error, len(launchers))
	for i := range launchers {
		cfg := &Config{Home: t.TempDir(), DataBackupPath: shared}
		require.NoError(t, os.MkdirAll(cfg.Root(), 0o755))
		require.NoError(t, os.Mkdir(filepath.Join(cfg.Home, "data"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(cfg.Home, "data", "node"), []byte(cfg.Home), 0o600))
		launchers[i] = Launcher{logger: log.NewNopLogger(), cfg: cfg, fw: &fileWatcher{currentInfo: plan}}
	}
	for _, launcher := range launchers {
		go func() { errs <- launcher.doBackup(t.Context()) }()
	}
	for range launchers {
		require.NoError(t, <-errs)
	}
	for _, launcher := range launchers {
		backup, err := launcher.readPendingBackup(plan)
		require.NoError(t, err)
		got, err := os.ReadFile(filepath.Join(backup.Directory, "node"))
		require.NoError(t, err)
		require.Equal(t, launcher.cfg.Home, string(got))
	}
}

func TestDoBackupMidFileCancel(t *testing.T) {
	home := t.TempDir()
	backupDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(home, "cosmovisor", "genesis", "bin"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(home, "data"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(home, "data", "upgrade-info.json"), []byte(`{"name":"chain2","height":10}`), 0o600))
	large := filepath.Join(home, "data", "big.bin")
	require.NoError(t, os.WriteFile(large, nil, 0o600))
	require.NoError(t, os.Truncate(large, 64<<20))

	cfg := &Config{
		Home:             home,
		Name:             "dummyd",
		UnsafeSkipBackup: false,
		DataBackupPath:   backupDir,
	}
	launcher := Launcher{logger: log.NewTestLogger(t), cfg: cfg}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	err := launcher.doBackup(backupProgressContext{Context: ctx, check: func() {
		paths, err := filepath.Glob(filepath.Join(backupDir, backupTempDirPrefix+"*", "big.bin"))
		require.NoError(t, err)
		for _, path := range paths {
			info, err := os.Stat(path)
			require.NoError(t, err)
			if info.Size() > 0 && info.Size() < 64<<20 {
				cancel()
			}
		}
	}})
	require.ErrorIs(t, err, context.Canceled)
	records, err := os.ReadDir(cfg.Root())
	require.NoError(t, err)
	require.Len(t, records, 1)
	require.Equal(t, "genesis", records[0].Name())

	entries, err := os.ReadDir(backupDir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

type undercountingWriter struct{ bytes.Buffer }

// os.File.ReadFrom omits the bytes that copy_file_range copied before it failed.
func (w *undercountingWriter) ReadFrom(r io.Reader) (int64, error) {
	n, err := w.Buffer.ReadFrom(r)
	return n / 2, err
}

func TestBackupReaderContinuesAfterShortCount(t *testing.T) {
	data := bytes.Repeat([]byte("0123456789abcdef"), 20<<20/16)
	var dst undercountingWriter
	_, err := io.Copy(&dst, backupReader{Reader: bytes.NewReader(data), ctx: t.Context()})
	require.NoError(t, err)
	require.True(t, bytes.Equal(data, dst.Bytes()), "copied %d of %d bytes", dst.Len(), len(data))
}

func TestDoBackupReadOnlySubdirCleanup(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	home := t.TempDir()
	backupDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(home, "cosmovisor", "genesis", "bin"), 0o755))
	roDataDir := filepath.Join(home, "data", "a-ro")
	require.NoError(t, os.MkdirAll(roDataDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(roDataDir, "state.bin"), []byte("ok"), 0o600))
	require.NoError(t, os.Chmod(roDataDir, 0o555))
	t.Cleanup(func() { _ = os.Chmod(roDataDir, 0o755) })
	require.NoError(t, os.WriteFile(filepath.Join(home, "data", "upgrade-info.json"), []byte(`{"name":"chain2","height":10}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(home, "data", "z-unreadable"), []byte("state"), 0))

	staleRo := filepath.Join(backupDir, ".data-backup-tmp-stale", "ro")
	require.NoError(t, os.MkdirAll(staleRo, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(staleRo, "old.txt"), []byte("stale"), 0o600))
	require.NoError(t, os.Chmod(staleRo, 0o555))
	t.Cleanup(func() { _ = os.Chmod(staleRo, 0o755) })

	cfg := &Config{
		Home:             home,
		Name:             "dummyd",
		UnsafeSkipBackup: false,
		DataBackupPath:   backupDir,
	}
	launcher := Launcher{logger: log.NewTestLogger(t), cfg: cfg}
	require.ErrorIs(t, launcher.doBackup(t.Context()), os.ErrPermission)

	entries, err := os.ReadDir(backupDir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestRunStepCommandWaitDelay(t *testing.T) {
	orig := stepCommandWaitDelay
	stepCommandWaitDelay = 100 * time.Millisecond
	t.Cleanup(func() { stepCommandWaitDelay = orig })

	dir := t.TempDir()
	readyFile := filepath.Join(dir, "ready")
	grandchildPidFile := filepath.Join(dir, "gc.pid")
	scriptPath := filepath.Join(dir, "hook.sh")
	script := fmt.Sprintf("#!/bin/sh\nsleep 30 &\necho $! > %q\ntouch %q\ntrap 'exit 143' TERM\nwhile :; do sleep 0.05; done\n", grandchildPidFile, readyFile)
	require.NoError(t, os.WriteFile(scriptPath, []byte(script), 0o600))
	require.NoError(t, os.Chmod(scriptPath, 0o700))

	t.Cleanup(func() {
		if bz, err := os.ReadFile(grandchildPidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(bz))); err == nil {
				if p, err := os.FindProcess(pid); err == nil {
					_ = p.Kill()
				}
			}
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		_, err := runStepCommand(ctx, log.NewNopLogger(), dir, scriptPath)
		errCh <- err
	}()

	require.Eventually(t, func() bool {
		_, err := os.Stat(readyFile)
		return err == nil
	}, 5*time.Second, 5*time.Millisecond)

	start := time.Now()
	cancel()

	select {
	case err := <-errCh:
		require.ErrorIs(t, err, context.Canceled)
		require.Less(t, time.Since(start), 2*time.Second)
	case <-time.After(2 * time.Second):
		require.FailNow(t, "runStepCommand did not respect WaitDelay when grandchild kept stdout open")
	}
}

func TestRunStepCommandBackgroundChild(t *testing.T) {
	origDelay, origInterval := stepCommandWaitDelay, warnInterval
	stepCommandWaitDelay, warnInterval = 100*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { stepCommandWaitDelay, warnInterval = origDelay, origInterval })

	for _, tc := range []struct {
		name  string
		sleep string
		stop  bool
	}{
		{name: "waits for the child", sleep: "0.5"},
		{name: "stop request ends the wait", sleep: "30", stop: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			scriptPath := filepath.Join(dir, "hook.sh")
			script := fmt.Sprintf("#!/bin/sh\n(sleep %s; touch child-done) &\necho ok\n", tc.sleep)
			require.NoError(t, os.WriteFile(scriptPath, []byte(script), 0o600))
			require.NoError(t, os.Chmod(scriptPath, 0o700))

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.stop {
				time.AfterFunc(300*time.Millisecond, cancel)
			}
			start := time.Now()
			var logs bytes.Buffer
			out, err := runStepCommand(ctx, log.NewLogger(&logs), dir, scriptPath)
			require.Less(t, time.Since(start), 5*time.Second)
			require.Contains(t, logs.String(), "still waiting")
			require.Contains(t, logs.String(), scriptPath)
			if tc.stop {
				require.ErrorIs(t, err, context.Canceled)
				require.NoFileExists(t, filepath.Join(dir, "child-done"))
				return
			}
			require.NoError(t, err)
			require.Equal(t, "ok\n", string(out))
			require.FileExists(t, filepath.Join(dir, "child-done"))
		})
	}
}

func TestRunStepCommandKillsTermIgnoringProcessGroup(t *testing.T) {
	orig := stepCommandWaitDelay
	stepCommandWaitDelay = 100 * time.Millisecond
	t.Cleanup(func() { stepCommandWaitDelay = orig })

	dir := t.TempDir()
	readyFile := filepath.Join(dir, "ready")
	grandchildPidFile := filepath.Join(dir, "gc.pid")
	scriptPath := filepath.Join(dir, "hook.sh")
	script := fmt.Sprintf("#!/bin/sh\ntrap '' TERM\nsleep 30 </dev/null >/dev/null 2>&1 &\necho $! > %q\ntouch %q\nwait\n", grandchildPidFile, readyFile)
	require.NoError(t, os.WriteFile(scriptPath, []byte(script), 0o600))
	require.NoError(t, os.Chmod(scriptPath, 0o700))

	t.Cleanup(func() {
		if bz, err := os.ReadFile(grandchildPidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(bz))); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		_, err := runStepCommand(ctx, log.NewNopLogger(), dir, scriptPath)
		errCh <- err
	}()

	require.Eventually(t, func() bool {
		_, err := os.Stat(readyFile)
		return err == nil
	}, 5*time.Second, 5*time.Millisecond)

	start := time.Now()
	cancel()

	select {
	case err := <-errCh:
		require.ErrorIs(t, err, context.Canceled)
		require.Less(t, time.Since(start), 2*time.Second)
	case <-time.After(2 * time.Second):
		require.FailNow(t, "runStepCommand did not return after cancel and WaitDelay")
	}

	bz, err := os.ReadFile(grandchildPidFile)
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(bz)))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return syscall.Kill(pid, 0) == syscall.ESRCH
	}, 500*time.Millisecond, 10*time.Millisecond, "SIGTERM-ignoring child process group must be killed")
}
