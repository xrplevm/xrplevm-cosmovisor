package cosmovisor

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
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
	cases := []struct {
		name      string
		script    string
		expect    dbm.BackendType
		expectErr string
	}{
		{
			name:   "pebbledb with stderr warning",
			script: "#!/bin/sh\necho 'WARN deprecated flag' >&2\necho '\"pebbledb\"'\n",
			expect: dbm.BackendType("pebbledb"),
		},
		{
			name:   "non-zero exit falls back to goleveldb",
			script: "#!/bin/sh\necho 'unknown command' >&2\nexit 1\n",
			expect: dbm.BackendType("goleveldb"),
		},
		{
			name:      "invalid stdout returns parse error",
			script:    "#!/bin/sh\necho '\"unterminated'\n",
			expectErr: "parse db_backend output",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			bin := filepath.Join(home, "dummyd")
			require.NoError(t, os.WriteFile(bin, []byte(tc.script), 0o600))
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
			if tc.expectErr != "" {
				require.ErrorContains(t, err, tc.expectErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.expect, got)
		})
	}
}

func TestFileWatcherDBBackendTimesOut(t *testing.T) {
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
	_, err := fw.dbBackend()
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, time.Since(start), 2*time.Second)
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

func TestFileWatcherEmptyUpgradeInfoRetry(t *testing.T) {
	upgradeFile := filepath.Join(t.TempDir(), "upgrade-info.json")
	require.NoError(t, os.WriteFile(upgradeFile, nil, 0o600))

	fw := &fileWatcher{
		filename: upgradeFile,
		interval: time.Millisecond,
		cancel:   make(chan bool),
		ticker:   time.NewTicker(time.Millisecond),
	}
	defer fw.ticker.Stop()

	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		close(ready)
		time.Sleep(2 * time.Millisecond)
		done <- os.WriteFile(upgradeFile, []byte(`{"name":"chain2","height":49}`), 0o600)
	}()
	<-ready

	require.True(t, fw.CheckUpdate(upgradetypes.Plan{}))
	require.NoError(t, <-done)
	require.Equal(t, "chain2", fw.currentInfo.Name)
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
		require.False(t, fw.CheckUpdate(upgradetypes.Plan{}))
	})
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
	require.NoError(t, err)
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

func TestDoBackupMidFileCancel(t *testing.T) {
	home := t.TempDir()
	backupDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(home, "cosmovisor", "genesis", "bin"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(home, "data"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(home, "data", "upgrade-info.json"), []byte(`{"name":"chain2","height":10}`), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(home, "data", "big.bin"), make([]byte, 64*1024*1024), 0o600))

	cfg := &Config{
		Home:             home,
		Name:             "dummyd",
		UnsafeSkipBackup: false,
		DataBackupPath:   backupDir,
	}
	launcher := Launcher{logger: log.NewTestLogger(t), cfg: cfg}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cr := ctxReader{ctx: ctx, r: bytes.NewReader([]byte("abcdef"))}
	buf := make([]byte, 3)
	n, err := cr.Read(buf)
	require.NoError(t, err)
	require.Equal(t, 3, n)

	done := make(chan error, 1)
	go func() {
		done <- launcher.doBackup(ctx)
	}()

	require.Eventually(t, func() bool {
		entries, err := os.ReadDir(backupDir)
		if err != nil {
			return false
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), backupTempDirPrefix) {
				if fi, err := os.Stat(filepath.Join(backupDir, entry.Name(), "big.bin")); err == nil && fi.Size() > 0 {
					return true
				}
			}
		}
		return false
	}, 5*time.Second, time.Millisecond)
	cancel()

	select {
	case err = <-done:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "doBackup did not cancel mid-file")
	}
	require.ErrorIs(t, err, context.Canceled)

	_, err = cr.Read(buf)
	require.ErrorIs(t, err, context.Canceled)

	entries, err := os.ReadDir(backupDir)
	require.NoError(t, err)
	require.Empty(t, entries)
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
	require.NoError(t, os.WriteFile(filepath.Join(home, "data", "z-big.bin"), make([]byte, 32*1024*1024), 0o600))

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

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- launcher.doBackup(ctx)
	}()

	require.Eventually(t, func() bool {
		select {
		case err := <-done:
			require.FailNowf(t, "doBackup returned before cancel", "err=%v", err)
		default:
		}
		entries, err := os.ReadDir(backupDir)
		if err != nil {
			return false
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), backupTempDirPrefix) && entry.Name() != ".data-backup-tmp-stale" {
				if _, err := os.Stat(filepath.Join(backupDir, entry.Name(), "a-ro", "state.bin")); err != nil {
					continue
				}
				if fi, err := os.Stat(filepath.Join(backupDir, entry.Name(), "z-big.bin")); err == nil && fi.Size() > 0 {
					return true
				}
			}
		}
		return false
	}, 5*time.Second, time.Millisecond)
	cancel()

	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "doBackup did not cancel")
	}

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
		_, err := runStepCommand(ctx, dir, scriptPath)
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
		_, err := runStepCommand(ctx, dir, scriptPath)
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
