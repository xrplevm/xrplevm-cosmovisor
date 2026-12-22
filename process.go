package cosmovisor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/otiai10/copy"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"cosmossdk.io/log/v2"

	"github.com/cosmos/cosmos-sdk/client/grpc/cmtservice"
	"github.com/cosmos/cosmos-sdk/x/upgrade/plan"
	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"
)

type Launcher struct {
	logger log.Logger
	cfg    *Config
	fw     *fileWatcher
}

func NewLauncher(logger log.Logger, cfg *Config) (Launcher, error) {
	fw, err := newUpgradeFileWatcher(cfg, logger)
	if err != nil {
		return Launcher{}, err
	}

	return Launcher{logger: logger, cfg: cfg, fw: fw}, nil
}

// loadBatchUpgradeFile loads the batch upgrade file into memory, sorted by
// their upgrade heights
func loadBatchUpgradeFile(cfg *Config) ([]upgradetypes.Plan, error) {
	var uInfos []upgradetypes.Plan
	upgradeInfoFile, err := os.ReadFile(cfg.UpgradeInfoBatchFilePath())
	if os.IsNotExist(err) {
		return uInfos, nil
	} else if err != nil {
		return nil, fmt.Errorf("error while reading %s: %w", cfg.UpgradeInfoBatchFilePath(), err)
	}

	if err = json.Unmarshal(upgradeInfoFile, &uInfos); err != nil {
		return nil, err
	}
	sort.Slice(uInfos, func(i, j int) bool {
		return uInfos[i].Height < uInfos[j].Height
	})
	return uInfos, nil
}

func sleepOrDone(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

type stopSignalKey struct{}

type stopSignalState struct {
	mu      sync.Mutex
	sig     os.Signal
	forward func(os.Signal)
}

func stopSignalFromContext(ctx context.Context) os.Signal {
	if state, ok := ctx.Value(stopSignalKey{}).(*stopSignalState); ok {
		state.mu.Lock()
		sig := state.sig
		state.mu.Unlock()
		if sig != nil {
			return sig
		}
	}
	return syscall.SIGTERM
}

func setStopForwarder(ctx context.Context, fn func(os.Signal)) func() {
	state, hasState := ctx.Value(stopSignalKey{}).(*stopSignalState)
	if hasState {
		state.mu.Lock()
		state.forward = fn
		sig := state.sig
		state.mu.Unlock()
		if sig != nil {
			fn(sig)
		}
	}

	done := make(chan struct{})
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		select {
		case <-ctx.Done():
			if hasState {
				state.mu.Lock()
				hasSig := state.sig != nil
				state.mu.Unlock()
				if hasSig {
					return
				}
			}
			fn(syscall.SIGTERM)
		case <-done:
		}
	}()

	return func() {
		if hasState {
			state.mu.Lock()
			state.forward = nil
			state.mu.Unlock()
		}
		close(done)
		<-watcherDone
	}
}

// NotifyStopSignal returns a context canceled when SIGINT, SIGTERM, or SIGQUIT arrives, keeping
// the signal handler active until the returned stop function is called.
func NotifyStopSignal(parent context.Context) (context.Context, func()) {
	state := &stopSignalState{}
	ctx, cancel := context.WithCancel(context.WithValue(parent, stopSignalKey{}, state))
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGQUIT, syscall.SIGTERM)
	stopCh := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case sig := <-sigs:
				state.mu.Lock()
				state.sig = sig
				fn := state.forward
				cancel()
				state.mu.Unlock()
				if fn != nil {
					fn(sig)
				}
			case <-parent.Done():
				cancel()
				return
			case <-stopCh:
				return
			}
		}
	}()
	var stopOnce sync.Once
	return ctx, func() {
		stopOnce.Do(func() {
			signal.Stop(sigs)
			close(stopCh)
			<-done
			cancel()
		})
	}
}

// BatchUpgradeWatcher starts a watcher loop that swaps upgrade manifests at the correct
// height, given the batch upgrade file. It watches the current state of the chain
// via the websocket API.
func BatchUpgradeWatcher(ctx context.Context, cfg *Config, logger log.Logger) {
	// load batch file in memory
	uInfos, err := loadBatchUpgradeFile(cfg)
	if err != nil {
		logger.Warn("failed to load batch upgrade file", "error", err)
		uInfos = []upgradetypes.Plan{}
	}

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		logger.Warn("failed to init watcher", "error", err)
		return
	}
	defer watcher.Close()
	err = watcher.Add(filepath.Dir(cfg.UpgradeInfoBatchFilePath()))
	if err != nil {
		logger.Warn("watcher failed to add upgrade directory", "error", err)
		return
	}

	var conn *grpc.ClientConn
	var grpcErr error

	defer func() {
		if conn != nil {
			if err := conn.Close(); err != nil {
				logger.Warn("couldn't stop gRPC client", "error", err)
			}
		}
	}()

	// Wait for the chain process to be ready
pollLoop:
	for {
		select {
		case <-ctx.Done():
			return
		default:
			conn, grpcErr = grpc.NewClient(cfg.GRPCAddress, grpc.WithTransportCredentials(insecure.NewCredentials()))
			if grpcErr == nil {
				break pollLoop
			}
			sleepOrDone(ctx, time.Second)
		}
	}

	client := cmtservice.NewServiceClient(conn)

	var prevUpgradeHeight int64 = -1

	logger.Info("starting the batch watcher loop")
	for {
		select {
		case event := <-watcher.Events:
			if event.Op&(fsnotify.Write|fsnotify.Create) != 0 {
				uInfos, err = loadBatchUpgradeFile(cfg)
				if err != nil {
					logger.Warn("failed to load batch upgrade file", "error", err)
					continue
				}
			}
		case err, ok := <-watcher.Errors:
			if ok {
				logger.Warn("batch watcher error", "error", err)
			}
		case <-ctx.Done():
			return
		default:
			if len(uInfos) == 0 {
				// prevent spending extra CPU cycles
				sleepOrDone(ctx, time.Second)
				continue
			}
			resp, err := client.GetLatestBlock(ctx, &cmtservice.GetLatestBlockRequest{})
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				logger.Warn("error getting latest block", "error", err)
				sleepOrDone(ctx, time.Second)
				continue
			}
			if resp.SdkBlock == nil {
				sleepOrDone(ctx, time.Second)
				continue
			}

			h := resp.SdkBlock.Header.Height
			upcomingUpgrade := uInfos[0].Height
			// replace upgrade-info and upgrade-info batch file
			if h > prevUpgradeHeight && h < upcomingUpgrade {
				jsonBytes, err := json.Marshal(uInfos[0])
				if err != nil {
					logger.Warn("error marshaling JSON for upgrade-info.json", "error", err, "upgrade", uInfos[0])
					continue
				}
				if err := AtomicWriteFile(cfg.UpgradeInfoFilePath(), jsonBytes, 0o600); err != nil {
					logger.Warn("error writing upgrade-info.json", "error", err)
					continue
				}
				uInfos = uInfos[1:]

				jsonBytes, err = json.Marshal(uInfos)
				if err != nil {
					logger.Warn("error marshaling JSON for upgrade-info.json.batch", "error", err, "upgrades", uInfos)
					continue
				}
				if err := AtomicWriteFile(cfg.UpgradeInfoBatchFilePath(), jsonBytes, 0o600); err != nil {
					logger.Warn("error writing upgrade-info.json.batch", "error", err)
					// remove the upgrade-info.json.batch file to avoid non-deterministic behavior
					err := os.Remove(cfg.UpgradeInfoBatchFilePath())
					if err != nil && !os.IsNotExist(err) {
						logger.Warn("error removing upgrade-info.json.batch", "error", err)
						return
					}
					continue
				}
				prevUpgradeHeight = upcomingUpgrade
			}

			// Add a small delay to avoid hammering the gRPC endpoint
			sleepOrDone(ctx, time.Second)
		}
	}
}

// Run launches the app in a subprocess and returns when the subprocess (app)
// exits (either when it dies, or *after* a successful upgrade.) and the upgrade is finished.
// Returns true if the upgrade request was detected and the upgrade process started.
func (l Launcher) Run(args []string, stdin io.Reader, stdout, stderr io.Writer) (bool, error) {
	ctx, stop := NotifyStopSignal(context.Background())
	defer stop()
	return l.RunContext(ctx, args, stdin, stdout, stderr)
}

// RunContext is like Run, using ctx for stop-signal cancellation across the app and upgrade steps.
func (l Launcher) RunContext(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (bool, error) {
	if ctx.Err() != nil {
		return false, nil
	}

	bin, err := l.cfg.CurrentBin()
	if err != nil {
		return false, fmt.Errorf("error resolving current binary: %w", err)
	}

	if err := plan.EnsureBinary(bin); err != nil {
		return false, fmt.Errorf("current binary is invalid: %w", err)
	}

	// Without the applied upgrade, its plan looks new and the upgrade runs again.
	if isStartCommand(args) {
		if _, err := l.cfg.UpgradeInfo(); errors.Is(err, fs.ErrPermission) {
			return false, fmt.Errorf("cannot check the applied upgrade, give the service user access to the cosmovisor directory: %w", err)
		}
	}

	l.fw.currentBin = bin
	l.fw.appArgs = args
	resume, err := l.resumePendingUpgrade()
	if err != nil {
		return false, err
	}
	if resume {
		return l.upgrade(ctx)
	}

	if !l.cfg.UnsafeSkipBackup && isStartCommand(args) {
		if link := firstUnverifiedBackupLink(filepath.Join(l.cfg.Home, "data")); link != "" {
			l.logger.Warn("backup will copy the symlink, not its target. Back up linked data separately before the upgrade. Automatic retries require a self-contained backup", "path", link)
		}
	}
	l.logger.Info("running app", "path", bin, "args", args)
	cmd := exec.Command(bin, args...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return false, fmt.Errorf("launching process %s %s failed: %w", bin, strings.Join(args, " "), err)
	}

	watcherCtx, cancelWatcher := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		BatchUpgradeWatcher(watcherCtx, l.cfg, l.logger)
	}()
	defer func() {
		cancelWatcher()
		wg.Wait()
	}()

	clearForward := setStopForwarder(ctx, func(sig os.Signal) {
		cancelWatcher()
		if err := cmd.Process.Signal(sig); err != nil && !errors.Is(err, os.ErrProcessDone) {
			l.logger.Error("failed to forward stop signal to app", "signal", sig, "error", err, "bin", bin)
		}
	})

	needsUpdate, err := l.waitForUpgradeOrExit(ctx, cmd)
	clearForward()
	cancelWatcher()
	wg.Wait()

	if ctx.Err() != nil {
		if needsUpdate {
			l.logger.Info("stop requested, skipping upgrade")
		}
		return false, err
	}
	if err != nil || !needsUpdate {
		return false, err
	}
	return l.upgrade(ctx)
}

func (l Launcher) upgrade(ctx context.Context) (bool, error) {
	if l.cfg.RestartDelay > 0 {
		l.logger.Info("waiting before upgrade", "delay", l.cfg.RestartDelay)
		sleepOrDone(ctx, l.cfg.RestartDelay)
		if ctx.Err() != nil {
			l.logger.Info("stop requested, skipping upgrade")
			return false, nil
		}
	}

	// The chain can rewrite a manual plan, for example to add the binary URLs,
	// after the watcher reads it.
	latest, err := parseUpgradeInfoFile(l.cfg.UpgradeInfoFilePath(), l.cfg.DisableRecase)
	if err == nil && latest.Name == l.fw.currentInfo.Name && latest.Height == l.fw.currentInfo.Height {
		l.fw.currentInfo = latest
	}

	if err := waitForUpgradeBinary(ctx, l.logger, l.cfg, l.fw.currentInfo); err != nil {
		if ctx.Err() != nil {
			return false, nil
		}
		return false, err
	}

	if err := l.backupForUpgrade(ctx); err != nil {
		if ctx.Err() != nil {
			return false, nil
		}
		return false, err
	}

	if err := l.doCustomPreUpgrade(ctx); err != nil {
		if ctx.Err() != nil {
			return false, nil
		}
		return false, err
	}

	if err := l.doPreUpgrade(ctx); err != nil {
		if ctx.Err() != nil {
			return false, nil
		}
		return false, err
	}

	if ctx.Err() != nil {
		return false, nil
	}
	if err := l.cfg.SetCurrentUpgrade(l.fw.currentInfo); err != nil {
		return false, err
	}
	if !l.cfg.UnsafeSkipBackup {
		if err := os.Remove(l.backupRecord(l.fw.currentInfo)); err != nil {
			l.logger.Warn("failed to remove pending backup record", "error", err)
		}
	}

	return true, nil
}

// WaitForUpgradeOrExit checks upgrade plan file created by the app.
// When it returns, the process (app) is finished.
//
// It returns (true, nil) if an upgrade should be initiated (and we killed the process)
// It returns (false, err) if the process died by itself
// It returns (false, nil) if the process exited normally without triggering an upgrade. This is very unlikely
// to happen with "start" but may happen with short-lived commands like `simd genesis export ...`
func (l Launcher) WaitForUpgradeOrExit(cmd *exec.Cmd) (bool, error) {
	l.fw.appArgs = cmd.Args[min(1, len(cmd.Args)):]
	return l.waitForUpgradeOrExit(context.Background(), cmd)
}

func (l Launcher) waitForUpgradeOrExit(ctx context.Context, cmd *exec.Cmd) (bool, error) {
	l.fw.dbEnv = daemonBlockStoreEnv(cmd)
	currentUpgrade, err := l.cfg.UpgradeInfo()
	if err != nil {
		// upgrade info not found do nothing
		currentUpgrade = upgradetypes.Plan{}
	}

	var cmdErr error
	cmdDone := make(chan struct{})
	go func() {
		cmdErr = cmd.Wait()
		close(cmdDone)
	}()

	select {
	case <-l.fw.MonitorUpdate(currentUpgrade):
		l.fw.Stop()
		if ctx.Err() != nil {
			<-cmdDone
			return false, cmdErr
		}
		// upgrade - kill the process and restart
		l.logger.Info("daemon shutting down in an attempt to restart")

		if l.cfg.ShutdownGrace > 0 {
			// Interrupt signal
			l.logger.Info("sent interrupt to app, waiting for exit")
			_ = cmd.Process.Signal(syscall.SIGTERM)

			// Timeout and kill
			select {
			case <-cmdDone:
				// Normal Exit
				l.logger.Info("app exited normally")
			case <-time.After(l.cfg.ShutdownGrace):
				l.logger.Info("DAEMON_SHUTDOWN_GRACE exceeded, killing app")
				// Kill after grace period
				_ = cmd.Process.Kill()
				<-cmdDone
			}
		} else {
			// Default: Immediate app kill
			_ = cmd.Process.Kill()
			<-cmdDone
		}
	case <-cmdDone:
		l.fw.Stop()
		// no error -> command exits normally (eg. short command like `gaiad version`)
		if ctx.Err() != nil || cmdErr == nil {
			return false, cmdErr
		}
		// A failed diagnostic command, such as status, must not start the upgrade.
		if !isStartCommand(l.fw.appArgs) {
			return false, cmdErr
		}
		// the app x/upgrade causes a panic and the app can die before the filewatcher finds the
		// update, so we need to recheck update-info file.
		ready, probeErr := l.fw.checkUpdate(ctx, currentUpgrade, true)
		if probeErr != nil {
			return false, errors.Join(cmdErr, probeErr)
		}
		if !ready {
			return false, cmdErr
		}
	}
	return true, nil
}

const backupTempDirPrefix = ".data-backup-tmp-"

func uniqueBackupDir(base string, now time.Time) (string, error) {
	baseName := fmt.Sprintf("data-backup-%d-%d-%d", now.Year(), now.Month(), now.Day())
	dst := filepath.Join(base, baseName)
	if _, err := os.Lstat(dst); os.IsNotExist(err) {
		return dst, nil
	} else if err != nil {
		return "", err
	}
	stamped := filepath.Join(base, fmt.Sprintf("%s-%02d%02d%02d", baseName, now.Hour(), now.Minute(), now.Second()))
	if _, err := os.Lstat(stamped); os.IsNotExist(err) {
		return stamped, nil
	} else if err != nil {
		return "", err
	}
	for i := 1; ; i++ {
		candidate := fmt.Sprintf("%s-%d", stamped, i)
		if _, err := os.Lstat(candidate); os.IsNotExist(err) {
			return candidate, nil
		} else if err != nil {
			return "", err
		}
	}
}

// Temporary trees can hold read-only directories, so each directory gets owner permissions first.
func removeTreeInRoot(root *os.Root, name string, info fs.FileInfo) error {
	if info.IsDir() {
		err := fs.WalkDir(root.FS(), name, func(path string, d fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if d.IsDir() {
				if err := root.Chmod(path, 0o700); err != nil && !errors.Is(err, fs.ErrNotExist) {
					return err
				}
			}
			return nil
		})
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	if err := root.RemoveAll(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func removePathInRoot(baseDir, name string) error {
	root, err := os.OpenRoot(baseDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()

	info, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return removeTreeInRoot(root, name, info)
}

func lockTempDir(dir *os.File) error {
	return syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

// createLockedTempDir returns a new directory and the open file that locks it.
// The lock ends when the file is closed or the process dies.
func createLockedTempDir(logger log.Logger, base, prefix string) (string, *os.File, error) {
	for {
		path, err := os.MkdirTemp(base, prefix)
		if err != nil {
			return "", nil, err
		}
		dir, err := os.Open(path)
		if err == nil {
			err = lockTempDir(dir)
			if err != nil && !errors.Is(err, syscall.EWOULDBLOCK) {
				logger.Warn("cannot lock the temporary directory, remove it by hand if cosmovisor is killed", "path", path, "error", err)
				return path, dir, nil
			}
			if err == nil {
				if _, err = os.Lstat(path); err == nil {
					return path, dir, nil
				}
			}
			_ = dir.Close()
		}
		// The cleanup of another process can remove the directory before we lock it.
		if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.EWOULDBLOCK) {
			return "", nil, err
		}
	}
}

// Another process can share the base directory. Remove only the directories that
// we can lock, because a failed lock can mean that a copy or download is in progress.
func removeStaleTempDirs(base, prefix string) error {
	root, err := os.OpenRoot(base)
	if err != nil {
		return err
	}
	defer root.Close()

	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), prefix) {
			continue
		}
		info, err := root.Lstat(entry.Name())
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		dir, err := root.Open(entry.Name())
		if err != nil {
			continue
		}
		if err := lockTempDir(dir); err != nil {
			_ = dir.Close()
			continue
		}
		err = removeTreeInRoot(root, entry.Name(), info)
		_ = dir.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (r ctxReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

type backupReader struct {
	io.Reader
	ctx context.Context
}

// Keep both files visible to io.CopyN so Linux can clone extents. Bound each
// request so a shutdown can interrupt the copy of a large database file.
func (r backupReader) WriteTo(dst io.Writer) (int64, error) {
	var written int64
	for {
		if err := r.ctx.Err(); err != nil {
			return written, err
		}
		n, err := io.CopyN(dst, r.Reader, 8<<20)
		written += n
		// A failed copy_file_range can make the count too small, so only an empty
		// copy proves the end of the file.
		if errors.Is(err, io.EOF) {
			if n == 0 {
				return written, nil
			}
			continue
		}
		if err != nil {
			return written, err
		}
	}
}

func (l Launcher) doBackup(ctx context.Context) error {
	if err := removeStaleTempDirs(l.cfg.DataBackupPath, backupTempDirPrefix); err != nil {
		return fmt.Errorf("error while cleaning stale data backup dirs: %w", err)
	}

	st := time.Now()
	tmpDir, lock, err := createLockedTempDir(l.logger, l.cfg.DataBackupPath, backupTempDirPrefix)
	if err != nil {
		return fmt.Errorf("error while creating temp data backup dir: %w", err)
	}
	defer lock.Close()
	committed := false
	defer func() {
		if !committed {
			_ = removePathInRoot(l.cfg.DataBackupPath, filepath.Base(tmpDir))
		}
	}()

	l.logger.Info("starting to take backup of data directory", "backup start time", st)

	src := filepath.Join(l.cfg.Home, "data")
	var unverifiedLink string
	// Setting CopyBufferSize hides the destination file from WriteTo.
	err = copy.Copy(src, tmpDir, copy.Options{
		OnSymlink: func(path string) copy.SymlinkAction {
			if unverifiedLink == "" && unverifiedBackupLink(src, path) {
				unverifiedLink = path
			}
			return copy.Shallow
		},
		Skip: func(os.FileInfo, string, string) (bool, error) {
			return false, ctx.Err()
		},
		WrapReader: func(r io.Reader) io.Reader {
			return backupReader{Reader: r, ctx: ctx}
		},
	})
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("error while taking data backup: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	record := l.backupRecord(l.fw.currentInfo)
	var dst string
	for !committed {
		dst, err = uniqueBackupDir(l.cfg.DataBackupPath, st)
		if err != nil {
			return fmt.Errorf("error while resolving data backup dir: %w", err)
		}
		// Record the destination first. A crash must never leave a published
		// snapshot that the next launch cannot identify.
		bz, err := json.Marshal(pendingBackup{Directory: dst, Command: l.backupCommand()})
		if err != nil {
			return err
		}
		if err := AtomicWriteFile(record, bz, 0o600); err != nil {
			return fmt.Errorf("error recording pending backup: %w", err)
		}
		if err := os.Rename(tmpDir, dst); err != nil {
			_ = os.Remove(record)
			// Another node that shares the directory can take the name first.
			if errors.Is(err, fs.ErrExist) {
				continue
			}
			return fmt.Errorf("error while finalizing data backup: %w", err)
		}
		committed = true
	}

	if unverifiedLink != "" {
		l.logger.Warn("backup copied the symlink, not its target. Do not rely on this backup for linked data. See the README recovery steps before retrying", "path", unverifiedLink, "backup saved at", dst)
		return nil
	}
	et := time.Now()
	l.logger.Info("backup completed", "backup saved at", dst, "backup completion time", et, "time taken to complete backup", et.Sub(st))

	return nil
}

var stepCommandWaitDelay = 5 * time.Second

func runStepCommand(ctx context.Context, logger log.Logger, dir, name string, args ...string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var out bytes.Buffer
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Stdout = &out
	cmd.Stderr = io.Discard // A pipe, so that Wait also waits for children that hold stderr.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	// Wait returns when the command and the children that hold its output end.
	var cmdErr error
	done := make(chan struct{})
	go func() {
		cmdErr = cmd.Wait()
		close(done)
	}()

	ticker := time.NewTicker(warnInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		select {
		case <-done:
			if ctx.Err() == nil {
				return out.Bytes(), cmdErr
			}
		case <-ticker.C:
			logger.Warn("still waiting for the command and the background processes that hold its output. Redirect the output of processes that must keep running", "command", name)
		case <-ctx.Done():
		}
	}

	sig, ok := stopSignalFromContext(ctx).(syscall.Signal)
	if !ok {
		sig = syscall.SIGTERM
	}
	_ = syscall.Kill(-cmd.Process.Pid, sig)
	select {
	case <-done:
	case <-time.After(stepCommandWaitDelay):
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	return nil, ctx.Err()
}

// doCustomPreUpgrade executes the custom preupgrade script if provided.
func (l Launcher) doCustomPreUpgrade(ctx context.Context) error {
	if l.cfg.CustomPreUpgrade == "" {
		return nil
	}

	// check if upgrade-info.json is not empty.
	var upgradePlan upgradetypes.Plan
	upgradeInfoFile, err := os.ReadFile(l.cfg.UpgradeInfoFilePath())
	if err != nil {
		return fmt.Errorf("error while reading upgrade-info.json: %w", err)
	}

	if err = json.Unmarshal(upgradeInfoFile, &upgradePlan); err != nil {
		return err
	}

	if err = upgradePlan.ValidateBasic(); err != nil {
		return fmt.Errorf("invalid upgrade plan: %w", err)
	}

	// check if preupgradeFile is executable file
	preupgradeFile := filepath.Join(l.cfg.Home, "cosmovisor", l.cfg.CustomPreUpgrade)
	l.logger.Info("looking for COSMOVISOR_CUSTOM_PREUPGRADE file", "file", preupgradeFile)
	info, err := os.Stat(preupgradeFile)
	if err != nil {
		l.logger.Error("COSMOVISOR_CUSTOM_PREUPGRADE file missing", "file", preupgradeFile)
		return err
	}
	if !info.Mode().IsRegular() {
		_, f := filepath.Split(preupgradeFile)
		return fmt.Errorf("COSMOVISOR_CUSTOM_PREUPGRADE: %s is not a regular file", f)
	}

	// Set the execute bit for only the current user
	// Given:  Current user - Group - Everyone
	//       0o     RWX     - RWX   - RWX
	oldMode := info.Mode().Perm()
	newMode := oldMode | 0o100
	if oldMode != newMode {
		if err := os.Chmod(preupgradeFile, newMode); err != nil {
			l.logger.Info("COSMOVISOR_CUSTOM_PREUPGRADE could not add execute permission")
			return errors.New("COSMOVISOR_CUSTOM_PREUPGRADE could not add execute permission")
		}
	}

	// Run preupgradeFile
	result, err := runStepCommand(ctx, l.logger, l.cfg.Home, preupgradeFile, upgradePlan.Name, fmt.Sprintf("%d", upgradePlan.Height))
	if err != nil {
		return err
	}

	l.logger.Info("COSMOVISOR_CUSTOM_PREUPGRADE result", "command", preupgradeFile, "argv1", upgradePlan.Name, "argv2", fmt.Sprintf("%d", upgradePlan.Height), "result", result)

	return nil
}

func (l *Launcher) doPreUpgrade(ctx context.Context) error {
	counter := 0
	for {
		if counter > l.cfg.PreUpgradeMaxRetries {
			return fmt.Errorf("pre-upgrade command failed. reached max attempt of retries - %d", l.cfg.PreUpgradeMaxRetries)
		}

		if err := l.executePreUpgradeCmd(ctx); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			counter++

			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				switch exitErr.ExitCode() {
				case 1:
					l.logger.Info("pre-upgrade command does not exist. continuing the upgrade.")
					return nil
				case 31:
					l.logger.Error("pre-upgrade command failed. retrying", "error", err, "attempt", counter)
					continue
				}
			}

			return fmt.Errorf("pre-upgrade command failed : %w", err)
		}

		l.logger.Info("pre-upgrade successful. continuing the upgrade.")
		return nil
	}
}

func (l *Launcher) executePreUpgradeCmd(ctx context.Context) error {
	result, err := runStepCommand(ctx, l.logger, "", l.cfg.UpgradeBin(l.fw.currentInfo.Name), "pre-upgrade")
	if err != nil {
		return err
	}

	l.logger.Info("pre-upgrade result", "result", result)
	return nil
}

// IsSkipUpgradeHeight checks if the upgrade plan must be ignored.
// If the height in the upgrade plan matches any of the heights provided in --unsafe-skip-upgrades, the app skips
// the upgrade and cosmovisor leaves the app running.
func IsSkipUpgradeHeight(args []string, upgradeInfo upgradetypes.Plan) bool {
	skipUpgradeHeights := UpgradeSkipHeights(args)
	for _, h := range skipUpgradeHeights {
		if int64(h) == upgradeInfo.Height {
			return true
		}
	}
	return false
}

// UpgradeSkipHeights gets all the heights provided via --unsafe-skip-upgrades
// (space-separated, =value, comma-separated, or repeated flags).
func UpgradeSkipHeights(args []string) []int {
	flag := fmt.Sprintf("--%s", FlagSkipUpgradeHeight)
	flagPrefix := flag + "="
	appendHeights := func(heights []int, val string) []int {
		for _, part := range strings.Split(val, ",") {
			if h, err := strconv.Atoi(part); err == nil {
				heights = append(heights, h)
			}
		}
		return heights
	}

	var heights []int
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if val, ok := strings.CutPrefix(arg, flagPrefix); ok {
			heights = appendHeights(heights, val)
			continue
		}
		if arg != flag {
			continue
		}
		for i+1 < len(args) {
			nextArg := args[i+1]
			if strings.HasPrefix(nextArg, "-") {
				break
			}
			heights = appendHeights(heights, nextArg)
			i++
		}
	}
	return heights
}
