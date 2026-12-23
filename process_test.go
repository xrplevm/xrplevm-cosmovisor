//go:build linux || darwin

package cosmovisor_test

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"cosmossdk.io/log/v2"

	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"

	"github.com/xrplevm/xrplevm-cosmovisor"
)

var workDir string

func init() {
	workDir, _ = os.Getwd()
}

// Keep the fixture's original behavior for all commands except status.
func addStatusCommand(t *testing.T, bin string, height int) {
	t.Helper()
	require.NoError(t, os.Rename(bin, bin+".app"))
	cosmovisor.WriteHeightDaemon(t, bin, height, `"$0.app" "$@"`)
}

// TestLaunchProcess will try running the script a few times and watch upgrades work properly
// and args are passed through
func TestLaunchProcess(t *testing.T) {
	// binaries from testdata/validate directory
	cfg := prepareConfig(
		t,
		fmt.Sprintf("%s/%s", workDir, "testdata/validate"),
		cosmovisor.Config{
			Name:             "dummyd",
			PollInterval:     15,
			UnsafeSkipBackup: true,
		},
	)
	addStatusCommand(t, cfg.GenesisBin(), 49)

	logger := log.NewTestLogger(t).With(log.ModuleKey, "cosmosvisor")

	// should run the genesis binary and produce expected output
	stdin, _ := os.Open(os.DevNull)
	stdout, stderr := newBuffer(), newBuffer()
	currentBin, err := cfg.CurrentBin()
	require.NoError(t, err)

	rPath, err := filepath.EvalSymlinks(cfg.GenesisBin())
	require.NoError(t, err)

	require.Equal(t, rPath, currentBin)

	launcher, err := cosmovisor.NewLauncher(logger, cfg)
	require.NoError(t, err)

	upgradeFile := cfg.UpgradeInfoFilePath()

	args := []string{"foo", "bar", "1234", upgradeFile}
	doUpgrade, err := launcher.Run(args, stdin, stdout, stderr)
	require.NoError(t, err)
	require.True(t, doUpgrade)
	require.Empty(t, stderr.String())
	require.Equal(t, fmt.Sprintf("Genesis foo bar 1234 %s\nUPGRADE \"chain2\" NEEDED at height: 49: {}\n", upgradeFile), stdout.String())

	// ensure this is upgraded now and produces new output
	currentBin, err = cfg.CurrentBin()
	require.NoError(t, err)

	rPath, err = filepath.EvalSymlinks(cfg.UpgradeBin("chain2"))
	require.NoError(t, err)

	require.Equal(t, rPath, currentBin)
	args = []string{"second", "run", "--verbose"}
	stdout.Reset()
	stderr.Reset()

	doUpgrade, err = launcher.Run(args, stdin, stdout, stderr)
	require.NoError(t, err)
	require.False(t, doUpgrade)
	require.Empty(t, stderr.String())
	require.Equal(t, "Chain 2 is live!\nArgs: second run --verbose\nFinished successfully\n", stdout.String())

	// ended without other upgrade
	rPath, err = filepath.EvalSymlinks(cfg.UpgradeBin("chain2"))
	require.NoError(t, err)

	require.Equal(t, rPath, currentBin)
}

func TestLaunchProcessPreUpgradeExitCode(t *testing.T) {
	cases := []struct {
		name          string
		script        string
		maxRetries    int
		expectUpgrade bool
		expectErr     string
		expectRuns    int
	}{
		{name: "0", script: "#!/bin/sh\nexit 0\n", expectUpgrade: true},
		{name: "1", script: "#!/bin/sh\nexit 1\n", expectUpgrade: true},
		{name: "2", script: "#!/bin/sh\nexit 2\n", expectErr: "pre-upgrade command failed"},
		{name: "30", script: "#!/bin/sh\nexit 30\n", expectErr: "pre-upgrade command failed"},
		{
			name:       "31 retries exhausted",
			script:     "#!/bin/sh\necho x >> %q\nexit 31\n",
			maxRetries: 2,
			expectErr:  "reached max attempt of retries - 2",
			expectRuns: 3,
		},
		{name: "signal death", script: "#!/bin/sh\nkill -KILL $$\n", expectErr: "pre-upgrade command failed"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := prepareConfig(
				t,
				fmt.Sprintf("%s/%s", workDir, "testdata/validate"),
				cosmovisor.Config{
					Name:                 "dummyd",
					PollInterval:         15,
					UnsafeSkipBackup:     true,
					PreUpgradeMaxRetries: tc.maxRetries,
				},
			)
			addStatusCommand(t, cfg.GenesisBin(), 49)
			runsFile := filepath.Join(cfg.Home, "preupgrade-runs")
			script := tc.script
			if tc.expectRuns > 0 {
				script = fmt.Sprintf(script, runsFile)
			}
			require.NoError(t, os.WriteFile(cfg.UpgradeBin("chain2"), []byte(script), 0o600))

			launcher, err := cosmovisor.NewLauncher(log.NewTestLogger(t).With(log.ModuleKey, "cosmosvisor"), cfg)
			require.NoError(t, err)

			stdin, _ := os.Open(os.DevNull)
			doUpgrade, err := launcher.Run([]string{"foo", "bar", "1234", cfg.UpgradeInfoFilePath()}, stdin, newBuffer(), newBuffer())
			require.Equal(t, tc.expectUpgrade, doUpgrade)
			if tc.expectUpgrade {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.expectErr)
				requireCurrentBin(t, cfg, cfg.GenesisBin())
			}
			if tc.expectRuns > 0 {
				bz, err := os.ReadFile(runsFile)
				require.NoError(t, err)
				require.Equal(t, tc.expectRuns, strings.Count(string(bz), "\n"))
			}
		})
	}
}

func TestLaunchProcessSkipUpgradeHeight(t *testing.T) {
	cfg := prepareConfig(
		t,
		fmt.Sprintf("%s/%s", workDir, "testdata/validate"),
		cosmovisor.Config{
			Name:             "dummyd",
			PollInterval:     15,
			UnsafeSkipBackup: true,
		},
	)

	launcher, err := cosmovisor.NewLauncher(log.NewTestLogger(t).With(log.ModuleKey, "cosmosvisor"), cfg)
	require.NoError(t, err)

	stdin, _ := os.Open(os.DevNull)
	addStatusCommand(t, cfg.GenesisBin(), 49)
	stdout := newBuffer()
	args := []string{"--unsafe-skip-upgrades", "49", "1234", cfg.UpgradeInfoFilePath()}
	doUpgrade, err := launcher.Run(args, stdin, stdout, newBuffer())
	require.NoError(t, err)
	require.False(t, doUpgrade)
	require.Contains(t, stdout.String(), "Never should be printed!!!")

	requireCurrentBin(t, cfg, cfg.GenesisBin())
}

func TestLaunchProcessSignalAfterUpgrade(t *testing.T) {
	cfg := prepareConfig(
		t,
		fmt.Sprintf("%s/%s", workDir, "testdata/signal"),
		cosmovisor.Config{
			Name:             "dummyd",
			PollInterval:     15,
			UnsafeSkipBackup: true,
		},
	)
	addStatusCommand(t, cfg.GenesisBin(), 49)

	logger := log.NewTestLogger(t).With(log.ModuleKey, "cosmosvisor")

	stdin, _ := os.Open(os.DevNull)
	stdout, stderr := newBuffer(), newBuffer()
	requireCurrentBin(t, cfg, cfg.GenesisBin())

	launcher, err := cosmovisor.NewLauncher(logger, cfg)
	require.NoError(t, err)

	ctx, stop := cosmovisor.NotifyStopSignal(context.Background())
	defer stop()

	upgradeFile := cfg.UpgradeInfoFilePath()
	args := []string{"foo", "bar", "1234", upgradeFile}
	doUpgrade, err := launcher.RunContext(ctx, args, stdin, stdout, stderr)
	require.NoError(t, err)
	require.True(t, doUpgrade)
	require.Empty(t, stderr.String())
	require.Equal(t, fmt.Sprintf("Genesis foo bar 1234 %s\nUPGRADE \"chain2\" NEEDED at height: 49: {}\n", upgradeFile), stdout.String())

	requireCurrentBin(t, cfg, cfg.UpgradeBin("chain2"))
	args = []string{"second", "run", "--verbose"}
	stdout.Reset()
	stderr.Reset()

	runErr := make(chan error, 1)
	go func() {
		doUpgrade, err = launcher.RunContext(ctx, args, stdin, stdout, stderr)
		runErr <- err
	}()
	require.Eventually(t, func() bool {
		return strings.Contains(stdout.String(), "Args: second run --verbose\n")
	}, 5*time.Second, 10*time.Millisecond)

	require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGTERM))
	select {
	case err = <-runErr:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "SIGTERM was not forwarded to the upgraded binary")
	}
	require.NoError(t, err)
	require.False(t, doUpgrade)
	require.Empty(t, stderr.String())
	require.Equal(t, "Chain 2 is live!\nArgs: second run --verbose\nReceived SIGTERM\n", stdout.String())
}

func TestHelperRunLauncher(t *testing.T) {
	if os.Getenv("COSMOVISOR_HELPER") != "1" {
		return
	}
	cfg := &cosmovisor.Config{
		Home:             os.Getenv("DAEMON_HOME"),
		Name:             "dummyd",
		PollInterval:     10 * time.Millisecond,
		UnsafeSkipBackup: true,
		CustomPreUpgrade: os.Getenv("COSMOVISOR_CUSTOM_PREUPGRADE"),
		GRPCAddress:      "localhost:9090",
	}
	if grpcAddress := os.Getenv("COSMOVISOR_HELPER_GRPC_ADDRESS"); grpcAddress != "" {
		cfg.GRPCAddress = grpcAddress
	}
	if shutdownGrace := os.Getenv("DAEMON_SHUTDOWN_GRACE"); shutdownGrace != "" {
		var err error
		cfg.ShutdownGrace, err = time.ParseDuration(shutdownGrace)
		require.NoError(t, err)
	}
	require.NoError(t, os.Chdir(cfg.Root()))
	launcher, err := cosmovisor.NewLauncher(cfg.Logger(os.Stdout), cfg)
	require.NoError(t, err)
	ctx, stop := cosmovisor.NotifyStopSignal(context.Background())
	defer stop()
	for ctx.Err() == nil {
		upgrade, err := launcher.RunContext(ctx, []string{"start", cfg.UpgradeInfoFilePath()}, nil, os.Stdout, os.Stderr)
		require.NoError(t, err)
		if !upgrade {
			return
		}
		fmt.Println("upgrade detected, relaunching")
	}
}

func TestLaunchProcessStop(t *testing.T) {
	for name, tc := range map[string]struct {
		hook             string
		hookScript       string
		marker           string
		shutdownGrace    string
		group            bool
		sig              syscall.Signal
		appPreUpgradeBin string
		env              []string
	}{
		"group":       {group: true},
		"interrupt":   {sig: syscall.SIGINT},
		"pre-upgrade": {hook: "preupgrade.sh", marker: "hook-started"},
		"pre-upgrade-child": {
			hook:   "preupgrade-child.sh",
			marker: "hook-child-started",
			hookScript: "#!/bin/sh\n" +
				"sleep 30 &\n" +
				"child=$!\n" +
				"echo \"$child\" > \"$DAEMON_HOME/hook-child-started.tmp\" && mv \"$DAEMON_HOME/hook-child-started.tmp\" \"$DAEMON_HOME/hook-child-started\"\n" +
				"wait \"$child\"\n",
		},
		"upgrade-halt": {marker: "shutdown-started", shutdownGrace: "5s"},
		"app-pre-upgrade": {
			marker: "pre-upgrade-started",
			appPreUpgradeBin: "#!/bin/sh\n" +
				"if [ \"$1\" = pre-upgrade ]; then\n" +
				"    trap 'kill $child 2>/dev/null; exit 1' TERM\n" +
				"    sleep 4 &\n" +
				"    child=$!\n" +
				"    echo $$ > \"$DAEMON_HOME/pre-upgrade-started.tmp\" && mv \"$DAEMON_HOME/pre-upgrade-started.tmp\" \"$DAEMON_HOME/pre-upgrade-started\"\n" +
				"    wait $child\n" +
				"    exit 0\n" +
				"fi\n" +
				"echo upgraded app started\n",
			env: []string{"GOMAXPROCS=1"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			home := copyTestData(t, filepath.Join(workDir, "testdata", "stop"))
			if tc.hookScript != "" {
				require.NoError(t, os.WriteFile(filepath.Join(home, "cosmovisor", tc.hook), []byte(tc.hookScript), 0o600))
			}
			if tc.appPreUpgradeBin != "" {
				require.NoError(t, os.WriteFile(filepath.Join(home, "cosmovisor", "upgrades", "chain2", "bin", "dummyd"), []byte(tc.appPreUpgradeBin), 0o600))
				require.NoError(t, os.WriteFile(filepath.Join(home, "data", "upgrade-info.json"), []byte(`{"name":"chain2","height":10}`), 0o600))
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			executable, err := os.Executable()
			require.NoError(t, err)
			cmd := exec.CommandContext(ctx, executable, "-test.run=^TestHelperRunLauncher$")
			cmd.Env = append(os.Environ(), "COSMOVISOR_HELPER=1", "DAEMON_HOME="+home,
				"COSMOVISOR_CUSTOM_PREUPGRADE="+tc.hook, "DAEMON_SHUTDOWN_GRACE="+tc.shutdownGrace)
			cmd.Env = append(cmd.Env, tc.env...)
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			cmd.WaitDelay = time.Second
			output := newBuffer()
			cmd.Stdout, cmd.Stderr = output, output
			require.NoError(t, cmd.Start())
			defer func() {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				if cmd.ProcessState == nil {
					_ = cmd.Wait()
				}
			}()
			require.Eventually(t, func() bool {
				if tc.marker != "" {
					_, err := os.Stat(filepath.Join(home, tc.marker))
					return err == nil
				}
				return strings.Contains(output.String(), "ready\n") &&
					strings.Contains(output.String(), "starting the batch watcher loop")
			}, 5*time.Second, 10*time.Millisecond)
			pid := cmd.Process.Pid
			if tc.group {
				pid = -pid
			}
			sig := tc.sig
			if sig == 0 {
				sig = syscall.SIGTERM
			}
			require.NoError(t, syscall.Kill(pid, sig))
			require.NoError(t, cmd.Wait(), "helper output:\n%s", output.String())
			require.NotContains(t, output.String(), "process already finished")
			require.NotContains(t, output.String(), "upgrade detected, relaunching")
			require.NotContains(t, output.String(), "upgraded app started")
			require.NotContains(t, output.String(), "pre-upgrade command does not exist")
			require.NoFileExists(t, filepath.Join(home, "pre-upgrade-ran"))
			current, err := filepath.EvalSymlinks(filepath.Join(home, "cosmovisor", "current"))
			require.NoError(t, err)
			genesis, err := filepath.EvalSymlinks(filepath.Join(home, "cosmovisor", "genesis"))
			require.NoError(t, err)
			require.Equal(t, genesis, current)
			if tc.shutdownGrace != "" {
				require.FileExists(t, filepath.Join(home, "data", "upgrade-info.json"))
			}
			if tc.hook != "" || tc.appPreUpgradeBin != "" {
				childPid, err := os.ReadFile(filepath.Join(home, tc.marker))
				require.NoError(t, err)
				pid, err := strconv.Atoi(strings.TrimSpace(string(childPid)))
				require.NoError(t, err)
				require.ErrorIs(t, syscall.Kill(pid, 0), syscall.ESRCH, "the upgrade step child still runs")
			}
		})
	}
}

func TestLaunchProcessCancelDuringRestartDelay(t *testing.T) {
	home := t.TempDir()
	genBin := filepath.Join(home, "cosmovisor", "genesis", "bin", "dummyd")
	upBin := filepath.Join(home, "cosmovisor", "upgrades", "chain2", "bin", "dummyd")
	require.NoError(t, os.MkdirAll(filepath.Dir(genBin), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Dir(upBin), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(home, "data"), 0o755))
	require.NoError(t, os.WriteFile(genBin, []byte("#!/bin/sh\nprintf '{\"name\":\"chain2\",\"height\":10}\\n' > \"$1\"\nexec sleep 30\n"), 0o600))
	require.NoError(t, os.Chmod(genBin, 0o700))
	addStatusCommand(t, genBin, 10)
	require.NoError(t, os.WriteFile(upBin, []byte("#!/bin/sh\nexit 0\n"), 0o600))
	require.NoError(t, os.Chmod(upBin, 0o700))

	cfg := &cosmovisor.Config{
		Home:             home,
		Name:             "dummyd",
		PollInterval:     15 * time.Millisecond,
		RestartDelay:     5 * time.Second,
		UnsafeSkipBackup: true,
	}
	t.Chdir(cfg.Root())

	logs := newBuffer()
	launcher, err := cosmovisor.NewLauncher(log.NewLogger(logs), cfg)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan struct{})
	var doUpgrade bool
	var runErr error
	go func() {
		defer close(done)
		doUpgrade, runErr = launcher.RunContext(ctx, []string{cfg.UpgradeInfoFilePath()}, nil, newBuffer(), newBuffer())
	}()

	require.Eventually(t, func() bool {
		return strings.Contains(logs.String(), "waiting before upgrade")
	}, 5*time.Second, 5*time.Millisecond)
	select {
	case <-done:
		require.FailNow(t, "RunContext returned before RestartDelay cancel")
	default:
	}

	start := time.Now()
	cancel()

	select {
	case <-done:
	case <-time.After(time.Second):
		require.FailNow(t, "RunContext did not cancel during RestartDelay")
	}
	require.Less(t, time.Since(start), time.Second)
	require.NoError(t, runErr)
	require.False(t, doUpgrade)
	require.Contains(t, logs.String(), "stop requested, skipping upgrade")
	requireCurrentBin(t, cfg, cfg.GenesisBin())
}

func TestNotifyStopSignalParentCancelStopsApp(t *testing.T) {
	home := t.TempDir()
	genBin := filepath.Join(home, "cosmovisor", "genesis", "bin", "dummyd")
	readyFile := filepath.Join(home, "ready")
	require.NoError(t, os.MkdirAll(filepath.Dir(genBin), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(home, "data"), 0o755))
	script := fmt.Sprintf("#!/bin/sh\ntrap 'exit 143' TERM\ntouch %q\nwhile :; do sleep 0.05; done\n", readyFile)
	require.NoError(t, os.WriteFile(genBin, []byte(script), 0o600))
	require.NoError(t, os.Chmod(genBin, 0o700))

	cfg := &cosmovisor.Config{
		Home:             home,
		Name:             "dummyd",
		PollInterval:     time.Hour,
		UnsafeSkipBackup: true,
	}
	t.Chdir(cfg.Root())

	launcher, err := cosmovisor.NewLauncher(log.NewTestLogger(t), cfg)
	require.NoError(t, err)

	parent, cancelParent := context.WithCancel(context.Background())
	defer cancelParent()
	ctx, stop := cosmovisor.NotifyStopSignal(parent)
	defer stop()

	done := make(chan struct{})
	var doUpgrade bool
	var runErr error
	go func() {
		defer close(done)
		doUpgrade, runErr = launcher.RunContext(ctx, nil, nil, newBuffer(), newBuffer())
	}()

	require.Eventually(t, func() bool {
		_, err := os.Stat(readyFile)
		return err == nil
	}, 5*time.Second, 10*time.Millisecond)

	cancelParent()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "RunContext did not stop when NotifyStopSignal parent canceled")
	}
	require.EqualError(t, runErr, "exit status 143")
	require.False(t, doUpgrade)
	require.NotPanics(t, func() {
		stop()
		stop()
	})
}

func TestNotifyStopSignalForwardsFollowUpSIGQUIT(t *testing.T) {
	home := t.TempDir()
	genBin := filepath.Join(home, "cosmovisor", "genesis", "bin", "dummyd")
	readyFile := filepath.Join(home, "ready")
	gotTermFile := filepath.Join(home, "got-term")
	gotQuitFile := filepath.Join(home, "got-quit")
	pidFile := filepath.Join(home, "child.pid")
	require.NoError(t, os.MkdirAll(filepath.Dir(genBin), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(home, "data"), 0o755))
	script := fmt.Sprintf("#!/bin/sh\necho $$ > %q\ntrap 'touch %q' TERM\ntrap 'touch %q; exit 0' QUIT\ntouch %q\nwhile :; do sleep 0.05; done\n", pidFile, gotTermFile, gotQuitFile, readyFile)
	require.NoError(t, os.WriteFile(genBin, []byte(script), 0o600))
	require.NoError(t, os.Chmod(genBin, 0o700))

	cfg := &cosmovisor.Config{
		Home:             home,
		Name:             "dummyd",
		PollInterval:     time.Hour,
		UnsafeSkipBackup: true,
	}
	t.Chdir(cfg.Root())

	launcher, err := cosmovisor.NewLauncher(log.NewTestLogger(t), cfg)
	require.NoError(t, err)

	ctx, stop := cosmovisor.NotifyStopSignal(context.Background())
	defer stop()

	done := make(chan struct{})
	var doUpgrade bool
	var runErr error
	go func() {
		defer close(done)
		doUpgrade, runErr = launcher.RunContext(ctx, nil, nil, newBuffer(), newBuffer())
	}()
	t.Cleanup(func() {
		if bz, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(bz))); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
		<-done
	})

	require.Eventually(t, func() bool {
		_, err := os.Stat(readyFile)
		return err == nil
	}, 5*time.Second, 10*time.Millisecond)

	require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGTERM))
	require.Eventually(t, func() bool {
		_, err := os.Stat(gotTermFile)
		return err == nil
	}, 2*time.Second, 10*time.Millisecond)

	require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGQUIT))
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "follow-up SIGQUIT was not forwarded after SIGTERM")
	}
	require.NoError(t, runErr)
	require.False(t, doUpgrade)
	require.FileExists(t, gotQuitFile)
}

func TestRunContextCancelDoesNotKillAppOnMonitorUpdate(t *testing.T) {
	home := t.TempDir()
	genBin := filepath.Join(home, "cosmovisor", "genesis", "bin", "dummyd")
	readyFile := filepath.Join(home, "ready")
	gotTermFile := filepath.Join(home, "got-term")
	flushedFile := filepath.Join(home, "flushed")
	require.NoError(t, os.MkdirAll(filepath.Dir(genBin), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(home, "data"), 0o755))
	script := fmt.Sprintf("#!/bin/sh\ntrap 'touch %q; sleep 0.25; touch %q; exit 0' TERM\ntouch %q\nwhile :; do sleep 0.02; done\n", gotTermFile, flushedFile, readyFile)
	require.NoError(t, os.WriteFile(genBin, []byte(script), 0o600))
	require.NoError(t, os.Chmod(genBin, 0o700))

	cfg := &cosmovisor.Config{
		Home:             home,
		Name:             "dummyd",
		PollInterval:     10 * time.Millisecond,
		UnsafeSkipBackup: true,
	}
	t.Chdir(cfg.Root())

	launcher, err := cosmovisor.NewLauncher(log.NewTestLogger(t), cfg)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan struct{})
	var doUpgrade bool
	var runErr error
	go func() {
		defer close(done)
		doUpgrade, runErr = launcher.RunContext(ctx, nil, nil, newBuffer(), newBuffer())
	}()

	require.Eventually(t, func() bool {
		_, err := os.Stat(readyFile)
		return err == nil
	}, 5*time.Second, 5*time.Millisecond)

	cancel()
	require.Eventually(t, func() bool {
		_, err := os.Stat(gotTermFile)
		return err == nil
	}, 5*time.Second, 5*time.Millisecond)

	require.NoError(t, os.WriteFile(cfg.UpgradeInfoFilePath(), []byte(`{"name":"chain2","height":10}`), 0o600))

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "RunContext did not exit after cancel")
	}
	require.NoError(t, runErr)
	require.False(t, doUpgrade)
	require.FileExists(t, flushedFile, "app must finish graceful shutdown instead of being SIGKILLed")
}

func TestLaunchProcessStopsBatchWatcherAfterAppExit(t *testing.T) {
	home := copyTestData(t, filepath.Join(workDir, "testdata", "stop"))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	grpcAddress := listener.Addr().String()
	require.NoError(t, listener.Close())
	batchFile := filepath.Join(home, "data", "upgrade-info.json.batch")
	require.NoError(t, os.WriteFile(batchFile, []byte(`[{"name":"chain3","height":1000}]`), 0o600))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	executable, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestHelperRunLauncher$")
	cmd.Env = append(os.Environ(), "COSMOVISOR_HELPER=1", "DAEMON_HOME="+home,
		"COSMOVISOR_CUSTOM_PREUPGRADE=preupgrade.sh", "DAEMON_SHUTDOWN_GRACE=",
		"COSMOVISOR_HELPER_GRPC_ADDRESS="+grpcAddress)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = time.Second
	output := newBuffer()
	cmd.Stdout, cmd.Stderr = output, output
	require.NoError(t, cmd.Start())
	defer func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}()
	require.NoError(t, cmd.Wait(), "helper output:\n%s", output.String())

	_, upgradeSteps, found := strings.Cut(output.String(), "looking for COSMOVISOR_CUSTOM_PREUPGRADE file")
	require.True(t, found, "helper output:\n%s", output.String())
	upgradeSteps, _, found = strings.Cut(upgradeSteps, "upgrade detected, relaunching")
	require.True(t, found, "helper output:\n%s", output.String())
	require.NotContains(t, upgradeSteps, "error getting latest block")
}

func TestBatchUpgradeWatcherStopsOnCancel(t *testing.T) {
	home := copyTestData(t, filepath.Join(workDir, "testdata", "stop"))
	cfg := &cosmovisor.Config{Home: home, Name: "dummyd", GRPCAddress: "localhost:9090"}
	output := newBuffer()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		cosmovisor.BatchUpgradeWatcher(ctx, cfg, cfg.Logger(output))
	}()
	require.Eventually(t, func() bool {
		return strings.Contains(output.String(), "starting the batch watcher loop")
	}, 5*time.Second, time.Millisecond)

	cancel()
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		require.FailNow(t, "the batch upgrade watcher did not return")
	}
}

func runBackupUpgrade(t *testing.T, cfg cosmovisor.Config, args ...string) (bool, error) {
	t.Helper()
	launcher, err := cosmovisor.NewLauncher(log.NewTestLogger(t), &cfg)
	require.NoError(t, err)
	return launcher.RunContext(t.Context(), args, nil, newBuffer(), newBuffer())
}

func failedPreUpgradeBackup(t *testing.T) (*cosmovisor.Config, string) {
	t.Helper()
	cfg := prepareConfig(t, filepath.Join(workDir, "testdata/validate"), cosmovisor.Config{
		Name:           "dummyd",
		PollInterval:   15 * time.Millisecond,
		DataBackupPath: t.TempDir(),
	})
	data := filepath.Join(cfg.Home, "data")
	db := filepath.Join(data, "stores", "application.db")
	require.NoError(t, os.MkdirAll(db, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(db, "000002.ldb"), []byte("second"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(db, "000001.ldb"), []byte("first"), 0o600))
	require.NoError(t, os.Symlink("stores/application.db", filepath.Join(data, "application.db")))

	// A manual plan does not halt the chain. Each start can advance the state.
	script := fmt.Sprintf(`#!/bin/sh
printf x >> %q
[ "$1" = start ] || exit 0
[ "$2" != --help ] && [ "$2" != -h ] || exit 0
printf x >> %q
plan=%q
[ -f "$plan" ] || echo '{"name":"chain2","height":49}' > "$plan"
exec sleep 30
`, filepath.Join(cfg.Home, "calls"), filepath.Join(data, "state"), cfg.UpgradeInfoFilePath())
	require.NoError(t, os.WriteFile(cfg.GenesisBin(), []byte(script), 0o600))
	addStatusCommand(t, cfg.GenesisBin(), 50)
	require.NoError(t, os.WriteFile(cfg.UpgradeBin("chain2"), []byte("#!/bin/sh\nexit 30\n"), 0o600))

	upgraded, err := runBackupUpgrade(t, *cfg, "start")
	require.ErrorContains(t, err, "pre-upgrade command failed")
	require.False(t, upgraded)
	requireCurrentBin(t, cfg, cfg.GenesisBin())
	entries, err := os.ReadDir(cfg.DataBackupPath)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	return cfg, filepath.Join(cfg.DataBackupPath, entries[0].Name())
}

func TestLaunchProcessRetryPendingBackup(t *testing.T) {
	cfg, backup := failedPreUpgradeBackup(t)
	cfg.Home += string(filepath.Separator)
	upgraded, err := runBackupUpgrade(t, *cfg, "start")
	require.ErrorContains(t, err, "pre-upgrade command failed")
	require.False(t, upgraded)
	requireCurrentBin(t, cfg, cfg.GenesisBin())

	require.NoError(t, os.WriteFile(cfg.UpgradeBin("chain2"), []byte("#!/bin/sh\nexit 0\n"), 0o600))
	for _, args := range [][]string{
		{"start", "--home", cfg.Home},
		{"--home", cfg.Home, "start"},
		{"--log_no_color", "--home=" + cfg.Home, "start"},
		{"--trace", "start"},
		{"", "start"},
		{"start", "--", "--help"},
		{"start", "--help=false"},
	} {
		upgraded, err := runBackupUpgrade(t, *cfg, args...)
		require.ErrorContains(t, err, "original start arguments", args)
		require.ErrorContains(t, err, ".pending-backup-")
		require.False(t, upgraded)
	}
	calls, err := os.ReadFile(filepath.Join(cfg.Home, "calls"))
	require.NoError(t, err)
	require.Equal(t, "x", string(calls), "only the initial launch should reach the old daemon")

	diagnostic := *cfg
	diagnostic.PollInterval = time.Hour
	diagnostic.DataBackupPath = cfg.Home
	for _, args := range [][]string{
		{"version"},
		{"status"},
		{"keys", "show", "start"},
		{"--home", "start", "status"},
		{"start", "--help"},
		{"start", "-h"},
	} {
		upgraded, err := runBackupUpgrade(t, diagnostic, args...)
		require.NoError(t, err, args)
		require.False(t, upgraded)
	}
	requireCurrentBin(t, cfg, cfg.GenesisBin())

	upgraded, err = runBackupUpgrade(t, *cfg, "start")
	require.NoError(t, err)
	require.True(t, upgraded)
	requireCurrentBin(t, cfg, cfg.UpgradeBin("chain2"))
	entries, err := os.ReadDir(cfg.DataBackupPath)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	for _, dir := range []string{backup, filepath.Join(cfg.Home, "data")} {
		state, err := os.ReadFile(filepath.Join(dir, "state"))
		require.NoError(t, err)
		require.Equal(t, "x", string(state))
	}
	db := filepath.Join(backup, "application.db")
	target, err := os.Readlink(db)
	require.NoError(t, err)
	require.Equal(t, "stores/application.db", target)
	for file, want := range map[string]string{"000001.ldb": "first", "000002.ldb": "second"} {
		got, err := os.ReadFile(filepath.Join(db, file))
		require.NoError(t, err)
		require.Equal(t, want, string(got))
	}
}

func TestLaunchProcessRejectInvalidPendingBackup(t *testing.T) {
	for _, name := range []string{
		"missing backup", "symlink to data", "missing file", "corrupt file", "changed nested file", "changed data",
		"extra file", "hard link to data", "cross-linked files", "changed permissions", "changed link", "external links",
	} {
		t.Run(name, func(t *testing.T) {
			cfg, backup := failedPreUpgradeBackup(t)
			switch name {
			case "missing backup":
				require.NoError(t, os.RemoveAll(backup))
			case "symlink to data":
				require.NoError(t, os.RemoveAll(backup))
				require.NoError(t, os.Symlink(filepath.Join(cfg.Home, "data"), backup))
			case "missing file":
				require.NoError(t, os.Remove(filepath.Join(backup, "state")))
			case "corrupt file":
				require.NoError(t, os.WriteFile(filepath.Join(backup, "state"), []byte("y"), 0o600))
			case "changed nested file":
				require.NoError(t, os.WriteFile(filepath.Join(backup, "stores", "application.db", "000001.ldb"), []byte("other"), 0o600))
			case "changed data":
				require.NoError(t, os.WriteFile(filepath.Join(cfg.Home, "data", "state"), []byte("y"), 0o600))
			case "extra file":
				require.NoError(t, os.WriteFile(filepath.Join(backup, "extra"), nil, 0o600))
			case "hard link to data":
				require.NoError(t, os.Remove(filepath.Join(backup, "state")))
				require.NoError(t, os.Link(filepath.Join(cfg.Home, "data", "state"), filepath.Join(backup, "state")))
			case "cross-linked files":
				data := filepath.Join(cfg.Home, "data")
				require.NoError(t, os.WriteFile(filepath.Join(data, "other"), []byte("first"), 0o600))
				require.NoError(t, os.Link(filepath.Join(data, "stores", "application.db", "000001.ldb"), filepath.Join(backup, "other")))
			case "changed permissions":
				require.NoError(t, os.Chmod(filepath.Join(backup, "state"), 0o400))
			case "changed link":
				link := filepath.Join(backup, "application.db")
				require.NoError(t, os.Remove(link))
				require.NoError(t, os.Symlink("stores", link))
			case "external links":
				target := t.TempDir()
				for _, dir := range []string{backup, filepath.Join(cfg.Home, "data")} {
					require.NoError(t, os.Symlink(target, filepath.Join(dir, "external")))
				}
			}
			require.NoError(t, os.WriteFile(cfg.UpgradeBin("chain2"), []byte("#!/bin/sh\nexit 0\n"), 0o600))
			before, err := os.ReadDir(cfg.DataBackupPath)
			require.NoError(t, err)
			upgraded, err := runBackupUpgrade(t, *cfg, "start")
			require.ErrorContains(t, err, "pending backup")
			require.ErrorContains(t, err, backup)
			require.False(t, upgraded)
			requireCurrentBin(t, cfg, cfg.GenesisBin())
			after, err := os.ReadDir(cfg.DataBackupPath)
			require.NoError(t, err)
			require.Len(t, after, len(before))
		})
	}
}

func TestLaunchProcessPendingBackupWithUnusablePlan(t *testing.T) {
	for _, name := range []string{"unreadable", "invalid"} {
		t.Run(name, func(t *testing.T) {
			if name == "unreadable" && os.Geteuid() == 0 {
				t.Skip("root ignores file permissions")
			}
			cfg, _ := failedPreUpgradeBackup(t)
			calls := filepath.Join(cfg.Home, "calls")
			require.NoError(t, os.WriteFile(cfg.GenesisBin(), fmt.Appendf(nil, "#!/bin/sh\nprintf \"$1\" >> %q\n", calls), 0o600))
			if name == "unreadable" {
				require.NoError(t, os.Chmod(cfg.UpgradeInfoFilePath(), 0))
			} else {
				require.NoError(t, os.WriteFile(cfg.UpgradeInfoFilePath(), []byte(`{"name":"chain2"`), 0o600))
			}

			upgraded, err := runBackupUpgrade(t, *cfg, "start")
			require.ErrorContains(t, err, cfg.UpgradeInfoFilePath())
			require.ErrorContains(t, err, ".pending-backup-")
			require.False(t, upgraded)
			_, err = runBackupUpgrade(t, *cfg, "status")
			require.NoError(t, err)
			got, err := os.ReadFile(calls)
			require.NoError(t, err)
			require.Equal(t, "xstatus", string(got), "start must not reach the old daemon")
		})
	}
}

func TestLaunchProcessRetryWithMatchingRestoredData(t *testing.T) {
	cfg, backup := failedPreUpgradeBackup(t)
	for _, dir := range []string{backup, filepath.Join(cfg.Home, "data")} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "state"), []byte("restored"), 0o600))
	}
	require.NoError(t, os.WriteFile(cfg.UpgradeBin("chain2"), []byte("#!/bin/sh\nexit 0\n"), 0o600))
	upgraded, err := runBackupUpgrade(t, *cfg, "start")
	require.NoError(t, err)
	require.True(t, upgraded)
	requireCurrentBin(t, cfg, cfg.UpgradeBin("chain2"))
	calls, err := os.ReadFile(filepath.Join(cfg.Home, "calls"))
	require.NoError(t, err)
	require.Equal(t, "x", string(calls))
}

func TestLaunchProcessDifferentPendingPlans(t *testing.T) {
	for _, plan := range []string{`{"name":"chain2","height":50}`, `{"name":"chain2","height":49,"info":"replacement"}`} {
		t.Run(plan, func(t *testing.T) {
			cfg, backup := failedPreUpgradeBackup(t)
			require.NoError(t, os.WriteFile(cfg.UpgradeInfoFilePath(), []byte(plan), 0o600))
			require.NoError(t, os.WriteFile(cfg.UpgradeBin("chain2"), []byte("#!/bin/sh\nexit 0\n"), 0o600))
			upgraded, err := runBackupUpgrade(t, *cfg, "start")
			require.NoError(t, err)
			require.True(t, upgraded)
			entries, err := os.ReadDir(cfg.DataBackupPath)
			require.NoError(t, err)
			require.Len(t, entries, 2)
			state, err := os.ReadFile(filepath.Join(backup, "state"))
			require.NoError(t, err)
			require.Equal(t, "x", string(state))
		})
	}
}

func TestLaunchProcessBackupLinkWarnings(t *testing.T) {
	for _, tc := range []struct {
		name, link, target string
		args               []string
		skip, early, late  bool
	}{
		{"data directory", ".", "", []string{"start"}, false, true, true},
		{"external database", "application.db", "../volume", []string{"--trace", "start"}, false, true, true},
		{"nested link", "stores/db", "../../volume", []string{"start"}, false, false, true},
		{"internal database", "application.db", "stores", []string{"start"}, false, false, false},
		{"backups disabled", "application.db", "../volume", []string{"start"}, true, false, false},
		{"diagnostic", "application.db", "../volume", []string{"version"}, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := prepareConfig(t, filepath.Join(workDir, "testdata/validate"), cosmovisor.Config{
				Name:             "dummyd",
				PollInterval:     15 * time.Millisecond,
				DataBackupPath:   t.TempDir(),
				UnsafeSkipBackup: tc.skip,
			})
			data := filepath.Join(cfg.Home, "data")
			volume := filepath.Join(cfg.Home, "volume")
			require.NoError(t, os.Mkdir(filepath.Join(data, "stores"), 0o700))
			if tc.link == "." {
				require.NoError(t, os.Rename(data, volume))
				require.NoError(t, os.Symlink(volume, data))
			} else {
				require.NoError(t, os.Mkdir(volume, 0o700))
				require.NoError(t, os.Symlink(tc.target, filepath.Join(data, tc.link)))
			}
			script := fmt.Sprintf(`#!/bin/sh
[ "$1" != version ] || exit 0
echo '{"name":"chain2","height":49}' > %q
exec sleep 30
`, cfg.UpgradeInfoFilePath())
			require.NoError(t, os.WriteFile(cfg.GenesisBin(), []byte(script), 0o600))
			addStatusCommand(t, cfg.GenesisBin(), 49)
			require.NoError(t, os.WriteFile(cfg.UpgradeBin("chain2"), []byte("#!/bin/sh\nexit 0\n"), 0o600))
			logs := newBuffer()
			launcher, err := cosmovisor.NewLauncher(log.NewLogger(logs), cfg)
			require.NoError(t, err)
			upgraded, err := launcher.RunContext(t.Context(), tc.args, nil, newBuffer(), newBuffer())
			require.NoError(t, err)
			require.Equal(t, tc.args[0] != "version", upgraded)
			before, after, found := strings.Cut(logs.String(), "running app")
			require.True(t, found)
			require.Equal(t, tc.early, strings.Contains(before, "backup will copy the symlink"))
			require.Equal(t, tc.late, strings.Contains(after, "backup copied the symlink"))
			if tc.late {
				require.Contains(t, after, filepath.Join(data, tc.link))
				require.NotContains(t, after, "backup completed")
			}
		})
	}
}

func TestDoBackupAtomicAndUniqueSameDay(t *testing.T) {
	backupDir := t.TempDir()
	staleTmp := filepath.Join(backupDir, ".data-backup-tmp-stale")
	require.NoError(t, os.MkdirAll(staleTmp, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(staleTmp, "old.txt"), []byte("stale"), 0o600))

	cfg := prepareConfig(
		t,
		fmt.Sprintf("%s/%s", workDir, "testdata/validate"),
		cosmovisor.Config{
			Name:             "dummyd",
			PollInterval:     15 * time.Millisecond,
			UnsafeSkipBackup: false,
			DataBackupPath:   backupDir,
		},
	)
	addStatusCommand(t, cfg.GenesisBin(), 49)
	require.NoError(t, os.WriteFile(filepath.Join(cfg.Home, "data", "state.txt"), []byte("v1"), 0o600))

	launcher, err := cosmovisor.NewLauncher(log.NewTestLogger(t), cfg)
	require.NoError(t, err)

	doUpgrade, err := launcher.Run([]string{"foo", "bar", "1234", cfg.UpgradeInfoFilePath()}, nil, newBuffer(), newBuffer())
	require.NoError(t, err)
	require.True(t, doUpgrade)

	require.NoError(t, os.Remove(filepath.Join(cfg.Root(), "current")))
	require.NoError(t, os.Remove(cfg.UpgradeInfoFilePath()))
	require.NoError(t, os.WriteFile(filepath.Join(cfg.Home, "data", "state.txt"), []byte("v2"), 0o600))
	cfg2 := &cosmovisor.Config{
		Home:             cfg.Home,
		Name:             cfg.Name,
		PollInterval:     cfg.PollInterval,
		UnsafeSkipBackup: false,
		DataBackupPath:   backupDir,
	}
	launcher2, err := cosmovisor.NewLauncher(log.NewTestLogger(t), cfg2)
	require.NoError(t, err)
	doUpgrade, err = launcher2.Run([]string{"foo", "bar", "1234", cfg2.UpgradeInfoFilePath()}, nil, newBuffer(), newBuffer())
	require.NoError(t, err)
	require.True(t, doUpgrade)

	entries, err := os.ReadDir(backupDir)
	require.NoError(t, err)
	require.Len(t, entries, 2, "two same-day backups must not merge into one directory")
	contents := make([]string, 0, 2)
	for _, entry := range entries {
		require.True(t, strings.HasPrefix(entry.Name(), "data-backup-"))
		bz, err := os.ReadFile(filepath.Join(backupDir, entry.Name(), "state.txt"))
		require.NoError(t, err)
		contents = append(contents, string(bz))
	}
	require.ElementsMatch(t, []string{"v1", "v2"}, contents)
}

func TestDoBackupErrorOnUnsearchableDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory execute permissions")
	}
	backupDir := t.TempDir()
	cfg := prepareConfig(
		t,
		fmt.Sprintf("%s/%s", workDir, "testdata/validate"),
		cosmovisor.Config{
			Name:             "dummyd",
			PollInterval:     15 * time.Millisecond,
			UnsafeSkipBackup: false,
			DataBackupPath:   backupDir,
		},
	)
	addStatusCommand(t, cfg.GenesisBin(), 49)
	require.NoError(t, os.Chmod(backupDir, 0o600))
	t.Cleanup(func() { _ = os.Chmod(backupDir, 0o700) })

	launcher, err := cosmovisor.NewLauncher(log.NewTestLogger(t), cfg)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, runErr := launcher.RunContext(ctx, []string{"foo", "bar", "1234", cfg.UpgradeInfoFilePath()}, nil, newBuffer(), newBuffer())
		done <- runErr
	}()

	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "doBackup hung on unsearchable backup directory")
	}
}

// TestPlanDisableRecase will test upgrades without lower case plan names
func TestPlanDisableRecase(t *testing.T) {
	// binaries from testdata/validate directory
	cfg := prepareConfig(
		t,
		fmt.Sprintf("%s/%s", workDir, "testdata/norecase"),
		cosmovisor.Config{
			Name:             "dummyd",
			PollInterval:     20,
			UnsafeSkipBackup: true,
			DisableRecase:    true,
		},
	)
	addStatusCommand(t, cfg.GenesisBin(), 49)

	logger := log.NewTestLogger(t).With(log.ModuleKey, "cosmosvisor")

	// should run the genesis binary and produce expected output
	stdin, _ := os.Open(os.DevNull)
	stdout, stderr := newBuffer(), newBuffer()
	currentBin, err := cfg.CurrentBin()
	require.NoError(t, err)

	rPath, err := filepath.EvalSymlinks(cfg.GenesisBin())
	require.NoError(t, err)

	require.Equal(t, rPath, currentBin)

	launcher, err := cosmovisor.NewLauncher(logger, cfg)
	require.NoError(t, err)

	upgradeFile := cfg.UpgradeInfoFilePath()

	args := []string{"foo", "bar", "1234", upgradeFile}
	doUpgrade, err := launcher.Run(args, stdin, stdout, stderr)
	require.NoError(t, err)
	require.True(t, doUpgrade)
	require.Empty(t, stderr.String())
	require.Equal(t, fmt.Sprintf("Genesis foo bar 1234 %s\nUPGRADE \"Chain2\" NEEDED at height: 49: {}\n", upgradeFile), stdout.String())

	// ensure this is upgraded now and produces new output
	currentBin, err = cfg.CurrentBin()
	require.NoError(t, err)

	rPath, err = filepath.EvalSymlinks(cfg.UpgradeBin("Chain2"))
	require.NoError(t, err)
	require.Equal(t, rPath, currentBin)
	args = []string{"second", "run", "--verbose"}
	stdout.Reset()
	stderr.Reset()

	doUpgrade, err = launcher.Run(args, stdin, stdout, stderr)
	require.NoError(t, err)
	require.False(t, doUpgrade)
	require.Empty(t, stderr.String())
	require.Equal(t, "Chain 2 is live!\nArgs: second run --verbose\nFinished successfully\n", stdout.String())

	// ended without other upgrade
	rPath, err = filepath.EvalSymlinks(cfg.UpgradeBin("Chain2"))
	require.NoError(t, err)
	require.Equal(t, rPath, currentBin)
}

func TestLaunchProcessWithRestartDelay(t *testing.T) {
	// binaries from testdata/validate directory
	cfg := prepareConfig(
		t,
		fmt.Sprintf("%s/%s", workDir, "testdata/validate"),
		cosmovisor.Config{
			Name:             "dummyd",
			RestartDelay:     5 * time.Second,
			PollInterval:     20,
			UnsafeSkipBackup: true,
		},
	)
	addStatusCommand(t, cfg.GenesisBin(), 49)

	logger := log.NewTestLogger(t).With(log.ModuleKey, "cosmosvisor")

	// should run the genesis binary and produce expected output
	stdin, _ := os.Open(os.DevNull)
	stdout, stderr := newBuffer(), newBuffer()
	currentBin, err := cfg.CurrentBin()
	require.NoError(t, err)

	rPath, err := filepath.EvalSymlinks(cfg.GenesisBin())
	require.NoError(t, err)
	require.Equal(t, rPath, currentBin)

	launcher, err := cosmovisor.NewLauncher(logger, cfg)
	require.NoError(t, err)

	upgradeFile := cfg.UpgradeInfoFilePath()

	start := time.Now()
	doUpgrade, err := launcher.Run([]string{"foo", "bar", "1234", upgradeFile}, stdin, stdout, stderr)
	require.NoError(t, err)
	require.True(t, doUpgrade)

	// may not be the best way but the fastest way to check we meet the delay
	// in addition to comparing both the runtime of this test and TestLaunchProcess in addition
	if time.Since(start) < cfg.RestartDelay {
		require.FailNow(t, "restart delay not met")
	}
}

// TestPlanShutdownGrace will test the shutdown grace period functionality
func TestPlanShutdownGrace(t *testing.T) {
	// binaries from testdata/validate directory
	cfg := prepareConfig(
		t,
		fmt.Sprintf("%s/%s", workDir, "testdata/dontdie"),
		cosmovisor.Config{
			Name:             "dummyd",
			PollInterval:     15,
			UnsafeSkipBackup: true,
			ShutdownGrace:    2 * time.Second,
		},
	)
	addStatusCommand(t, cfg.GenesisBin(), 49)

	logger := log.NewTestLogger(t).With(log.ModuleKey, "cosmosvisor")

	// should run the genesis binary and produce expected output
	stdin, _ := os.Open(os.DevNull)
	stdout, stderr := newBuffer(), newBuffer()
	currentBin, err := cfg.CurrentBin()
	require.NoError(t, err)
	rPath, err := filepath.EvalSymlinks(cfg.GenesisBin())
	require.NoError(t, err)
	require.Equal(t, rPath, currentBin)

	launcher, err := cosmovisor.NewLauncher(logger, cfg)
	require.NoError(t, err)

	upgradeFile := cfg.UpgradeInfoFilePath()

	args := []string{"foo", "bar", "1234", upgradeFile}
	doUpgrade, err := launcher.Run(args, stdin, stdout, stderr)
	require.NoError(t, err)
	require.True(t, doUpgrade)
	require.Empty(t, stderr.String())
	require.Equal(t, fmt.Sprintf("Genesis foo bar 1234 %s\nUPGRADE \"Chain2\" NEEDED at height: 49: {}\nWARN Need Flush\nFlushed\n", upgradeFile), stdout.String())

	// ensure this is upgraded now and produces new output
	currentBin, err = cfg.CurrentBin()
	require.NoError(t, err)

	rPath, err = filepath.EvalSymlinks(cfg.UpgradeBin("chain2"))
	require.NoError(t, err)
	require.Equal(t, rPath, currentBin)
	args = []string{"second", "run", "--verbose"}
	stdout.Reset()
	stderr.Reset()

	doUpgrade, err = launcher.Run(args, stdin, stdout, stderr)
	require.NoError(t, err)
	require.False(t, doUpgrade)
	require.Empty(t, stderr.String())
	require.Equal(t, "Chain 2 is live!\nArgs: second run --verbose\nFinished successfully\n", stdout.String())

	// ended without other upgrade
	rPath, err = filepath.EvalSymlinks(cfg.UpgradeBin("chain2"))
	require.NoError(t, err)
	require.Equal(t, rPath, currentBin)
}

// TestLaunchProcess will try running the script a few times and watch upgrades work properly
// and args are passed through
func TestLaunchProcessWithDownloads(t *testing.T) {
	// test case upgrade path (binaries from testdata/download directory):
	// genesis -> chain2-zip_bin
	// chain2-zip_bin -> ref_to_chain3-zip_dir.json = (json for the next download instructions) -> chain3-zip_dir
	// chain3-zip_dir - doesn't upgrade
	cfg := prepareConfig(
		t,
		fmt.Sprintf("%s/%s", workDir, "testdata/download"),
		cosmovisor.Config{
			Name:                  "autod",
			AllowDownloadBinaries: true,
			PollInterval:          100,
			UnsafeSkipBackup:      true,
		},
	)

	logger := log.NewTestLogger(t).With(log.ModuleKey, "cosmovisor")
	addStatusCommand(t, cfg.GenesisBin(), 49)
	upgradeFilename := cfg.UpgradeInfoFilePath()

	// should run the genesis binary and produce expected output
	currentBin, err := cfg.CurrentBin()
	require.NoError(t, err)
	rPath, err := filepath.EvalSymlinks(cfg.GenesisBin())
	require.NoError(t, err)
	require.Equal(t, rPath, currentBin)

	launcher, err := cosmovisor.NewLauncher(logger, cfg)
	require.NoError(t, err)

	stdin, _ := os.Open(os.DevNull)
	stdout, stderr := newBuffer(), newBuffer()
	args := []string{"some", "args", upgradeFilename}
	doUpgrade, err := launcher.Run(args, stdin, stdout, stderr)
	require.NoError(t, err)
	require.True(t, doUpgrade)
	require.Empty(t, stderr.String())
	require.Equal(t, "Genesis autod. Args: some args "+upgradeFilename+"\n"+`ERROR: UPGRADE "chain2" NEEDED at height: 49: zip_binary`+"\n", stdout.String())
	currentBin, err = cfg.CurrentBin()
	require.NoError(t, err)

	rPath, err = filepath.EvalSymlinks(cfg.UpgradeBin("chain2"))
	require.NoError(t, err)
	require.Equal(t, rPath, currentBin)

	// start chain2
	addStatusCommand(t, currentBin, 936)
	stdout.Reset()
	stderr.Reset()
	args = []string{"run", "--fast", upgradeFilename}
	doUpgrade, err = launcher.Run(args, stdin, stdout, stderr)
	require.NoError(t, err)

	require.Empty(t, stderr.String())
	require.Equal(t, "Chain 2 from zipped binary\nArgs: run --fast "+upgradeFilename+"\n"+`ERROR: UPGRADE "chain3" NEEDED at height: 936: ref_to_chain3-zip_dir.json module=main`+"\n", stdout.String())
	// ended with one more upgrade
	require.True(t, doUpgrade)
	currentBin, err = cfg.CurrentBin()
	require.NoError(t, err)
	rPath, err = filepath.EvalSymlinks(cfg.UpgradeBin("chain3"))
	require.NoError(t, err)
	require.Equal(t, rPath, currentBin)

	// run the last chain
	args = []string{"end", "--halt", upgradeFilename}
	stdout.Reset()
	stderr.Reset()
	doUpgrade, err = launcher.Run(args, stdin, stdout, stderr)
	require.NoError(t, err)
	require.False(t, doUpgrade)
	require.Empty(t, stderr.String())
	require.Equal(t, "Chain 3 from zipped directory\nArgs: end --halt "+upgradeFilename+"\n", stdout.String())

	// and this doesn't upgrade
	currentBin, err = cfg.CurrentBin()
	require.NoError(t, err)
	rPath, err = filepath.EvalSymlinks(cfg.UpgradeBin("chain3"))
	require.NoError(t, err)
	require.Equal(t, rPath, currentBin)
}

// TestLaunchProcessWithDownloadsAndMissingPreupgrade will try running the script a few times and watch upgrades work properly
// and args are passed through
func TestLaunchProcessWithDownloadsAndMissingPreupgrade(t *testing.T) {
	// test case upgrade path (binaries from testdata/download directory):
	// genesis -> chain2-zip_bin
	// chain2-zip_bin -> ref_to_chain3-zip_dir.json = (json for the next download instructions) -> chain3-zip_dir
	// chain3-zip_dir - doesn't upgrade
	cfg := prepareConfig(
		t,
		fmt.Sprintf("%s/%s", workDir, "testdata/download"),
		cosmovisor.Config{
			Name:                  "autod",
			AllowDownloadBinaries: true,
			PollInterval:          100,
			UnsafeSkipBackup:      true,
			CustomPreUpgrade:      "missing.sh",
		},
	)

	logger := log.NewTestLogger(t).With(log.ModuleKey, "cosmovisor")
	addStatusCommand(t, cfg.GenesisBin(), 49)
	upgradeFilename := cfg.UpgradeInfoFilePath()

	// should run the genesis binary and produce expected output
	currentBin, err := cfg.CurrentBin()
	require.NoError(t, err)

	rPath, err := filepath.EvalSymlinks(cfg.GenesisBin())
	require.NoError(t, err)
	require.Equal(t, rPath, currentBin)
	launcher, err := cosmovisor.NewLauncher(logger, cfg)
	require.NoError(t, err)

	// Missing Preupgrade Script
	stdin, _ := os.Open(os.DevNull)
	stdout, stderr := newBuffer(), newBuffer()
	args := []string{"some", "args", upgradeFilename}
	_, err = launcher.Run(args, stdin, stdout, stderr)

	require.ErrorContains(t, err, "missing.sh")
	require.ErrorIs(t, err, fs.ErrNotExist)
}

// TestLaunchProcessWithDownloadsAndPreupgrade will try running the script a few times and watch upgrades work properly
// and args are passed through
func TestLaunchProcessWithDownloadsAndPreupgrade(t *testing.T) {
	// test case upgrade path (binaries from testdata/download directory):
	// genesis -> chain2-zip_bin
	// chain2-zip_bin -> ref_to_chain3-zip_dir.json = (json for the next download instructions) -> chain3-zip_dir
	// chain3-zip_dir - doesn't upgrade
	cfg := prepareConfig(
		t,
		fmt.Sprintf("%s/%s", workDir, "testdata/download"),
		cosmovisor.Config{
			Name:                  "autod",
			AllowDownloadBinaries: true,
			PollInterval:          100,
			UnsafeSkipBackup:      true,
			CustomPreUpgrade:      "preupgrade.sh",
		},
	)

	buf := newBuffer() // inspect output using buf.String()
	logger := log.NewLogger(buf).With(log.ModuleKey, "cosmovisor")
	addStatusCommand(t, cfg.GenesisBin(), 49)
	upgradeFilename := cfg.UpgradeInfoFilePath()

	// should run the genesis binary and produce expected output
	currentBin, err := cfg.CurrentBin()
	require.NoError(t, err)
	rPath, err := filepath.EvalSymlinks(cfg.GenesisBin())
	require.NoError(t, err)
	require.Equal(t, rPath, currentBin)
	launcher, err := cosmovisor.NewLauncher(logger, cfg)
	require.NoError(t, err)

	stdin, _ := os.Open(os.DevNull)
	stdout, stderr := newBuffer(), newBuffer()
	args := []string{"some", "args", upgradeFilename}
	doUpgrade, err := launcher.Run(args, stdin, stdout, stderr)

	require.NoError(t, err)
	require.True(t, doUpgrade)
	require.Empty(t, stderr.String())
	require.Equal(t, "Genesis autod. Args: some args "+upgradeFilename+"\n"+`ERROR: UPGRADE "chain2" NEEDED at height: 49: zip_binary`+"\n", stdout.String())
	currentBin, err = cfg.CurrentBin()
	require.NoError(t, err)

	rPath, err = filepath.EvalSymlinks(cfg.UpgradeBin("chain2"))
	require.NoError(t, err)
	require.Equal(t, rPath, currentBin)

	// should have preupgrade.sh results
	require.FileExists(t, filepath.Join(cfg.Home, "upgrade_name_chain2_height_49"))

	// start chain2
	addStatusCommand(t, currentBin, 936)
	stdout.Reset()
	stderr.Reset()
	args = []string{"run", "--fast", upgradeFilename}
	doUpgrade, err = launcher.Run(args, stdin, stdout, stderr)
	require.NoError(t, err)

	require.Empty(t, stderr.String())
	require.Equal(t, "Chain 2 from zipped binary\nArgs: run --fast "+upgradeFilename+"\n"+`ERROR: UPGRADE "chain3" NEEDED at height: 936: ref_to_chain3-zip_dir.json module=main`+"\n", stdout.String())
	// ended with one more upgrade
	require.True(t, doUpgrade)
	currentBin, err = cfg.CurrentBin()
	require.NoError(t, err)
	rPath, err = filepath.EvalSymlinks(cfg.UpgradeBin("chain3"))
	require.NoError(t, err)
	require.Equal(t, rPath, currentBin)

	// should have preupgrade.sh results
	require.FileExists(t, filepath.Join(cfg.Home, "upgrade_name_chain3_height_936"))

	// run the last chain
	args = []string{"end", "--halt", upgradeFilename}
	stdout.Reset()
	stderr.Reset()
	doUpgrade, err = launcher.Run(args, stdin, stdout, stderr)
	require.NoError(t, err)
	require.False(t, doUpgrade)
	require.Empty(t, stderr.String())
	require.Equal(t, "Chain 3 from zipped directory\nArgs: end --halt "+upgradeFilename+"\n", stdout.String())

	// and this doesn't upgrade
	currentBin, err = cfg.CurrentBin()
	require.NoError(t, err)
	rPath, err = filepath.EvalSymlinks(cfg.UpgradeBin("chain3"))
	require.NoError(t, err)
	require.Equal(t, rPath, currentBin)
}

// TestSkipUpgrade tests heights that are identified to be skipped and returns whether the upgrade height matches the skip heights
func TestSkipUpgrade(t *testing.T) {
	cases := []struct {
		args        []string
		upgradeInfo upgradetypes.Plan
		expectRes   bool
	}{{
		args:        []string{"appb", "start", "--unsafe-skip-upgrades"},
		upgradeInfo: upgradetypes.Plan{Name: "upgrade1", Info: "some info", Height: 123},
		expectRes:   false,
	}, {
		args:        []string{"appb", "start", "--unsafe-skip-upgrades", "--abcd"},
		upgradeInfo: upgradetypes.Plan{Name: "upgrade1", Info: "some info", Height: 123},
		expectRes:   false,
	}, {
		args:        []string{"appb", "start", "--unsafe-skip-upgrades", "10", "--abcd"},
		upgradeInfo: upgradetypes.Plan{Name: "upgrade1", Info: "some info", Height: 11},
		expectRes:   false,
	}, {
		args:        []string{"appb", "start", "--unsafe-skip-upgrades", "10", "20", "--abcd"},
		upgradeInfo: upgradetypes.Plan{Name: "upgrade1", Info: "some info", Height: 20},
		expectRes:   true,
	}, {
		args:        []string{"appb", "start", "--unsafe-skip-upgrades", "10", "20", "--abcd", "34"},
		upgradeInfo: upgradetypes.Plan{Name: "upgrade1", Info: "some info", Height: 34},
		expectRes:   false,
	}, {
		args:        []string{"appb", "start", "--unsafe-skip-upgrades=20"},
		upgradeInfo: upgradetypes.Plan{Name: "upgrade1", Info: "some info", Height: 20},
		expectRes:   true,
	}, {
		args:        []string{"appb", "start", "--unsafe-skip-upgrades", "10,20"},
		upgradeInfo: upgradetypes.Plan{Name: "upgrade1", Info: "some info", Height: 20},
		expectRes:   true,
	}, {
		args:        []string{"appb", "start", "--unsafe-skip-upgrades", "10", "--unsafe-skip-upgrades", "20"},
		upgradeInfo: upgradetypes.Plan{Name: "upgrade1", Info: "some info", Height: 20},
		expectRes:   true,
	}}

	for i := range cases {
		tc := cases[i]
		require := require.New(t)
		h := cosmovisor.IsSkipUpgradeHeight(tc.args, tc.upgradeInfo)
		require.Equal(tc.expectRes, h)
	}
}

func TestUpgradeSkipHeights(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want []int
	}{
		{name: "no arguments", args: []string{}},
		{name: "no skip flag", args: []string{"appb", "start"}},
		{name: "skip flag without a value", args: []string{"appb", "start", "--unsafe-skip-upgrades"}},
		{name: "next flag is not a value", args: []string{"appb", "start", "--unsafe-skip-upgrades", "--abcd"}},
		{name: "one value", args: []string{"appb", "start", "--unsafe-skip-upgrades", "10", "--abcd"}, want: []int{10}},
		{name: "space-separated values", args: []string{"appb", "start", "--unsafe-skip-upgrades", "10", "20", "--abcd"}, want: []int{10, 20}},
		{name: "value after another flag is ignored", args: []string{"appb", "start", "--unsafe-skip-upgrades", "10", "20", "--abcd", "34"}, want: []int{10, 20}},
		{name: "invalid value before a valid value", args: []string{"appb", "start", "--unsafe-skip-upgrades", "10", "as", "20", "--abcd"}, want: []int{10, 20}},
		{name: "one value after equals", args: []string{"appb", "start", "--unsafe-skip-upgrades=10"}, want: []int{10}},
		{name: "comma-separated values after equals", args: []string{"appb", "start", "--unsafe-skip-upgrades=10,20"}, want: []int{10, 20}},
		{name: "comma-separated values", args: []string{"appb", "start", "--unsafe-skip-upgrades", "10,20", "--abcd"}, want: []int{10, 20}},
		{name: "repeated skip flag", args: []string{"appb", "start", "--unsafe-skip-upgrades", "10", "--unsafe-skip-upgrades", "20"}, want: []int{10, 20}},
		{name: "skip flag after end of options is ignored", args: []string{"appb", "start", "--unsafe-skip-upgrades=10", "--", "--unsafe-skip-upgrades=20"}, want: []int{10}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, cosmovisor.UpgradeSkipHeights(tc.args))
		})
	}
}

// buffer is a thread safe bytes buffer
type buffer struct {
	b bytes.Buffer
	m sync.Mutex
}

func newBuffer() *buffer {
	return &buffer{}
}

func (b *buffer) Write(bz []byte) (int, error) {
	b.m.Lock()
	defer b.m.Unlock()
	return b.b.Write(bz)
}

func (b *buffer) String() string {
	b.m.Lock()
	defer b.m.Unlock()
	return b.b.String()
}

func (b *buffer) Reset() {
	b.m.Lock()
	defer b.m.Unlock()
	b.b.Reset()
}
