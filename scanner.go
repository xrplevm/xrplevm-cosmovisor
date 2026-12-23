package cosmovisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"cosmossdk.io/log/v2"

	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"
)

var (
	statusProbeTimeout = 30 * time.Second
	warnInterval       = time.Minute
)

type fileWatcher struct {
	logger           log.Logger
	permissionDenied bool
	statusWarnAt     time.Time // when to warn if status still fails, zero if it works
	planInvalid      bool
	planWarnAt       time.Time

	daemonHome string
	filename   string // full path to a watched file
	interval   time.Duration

	currentBin  string
	currentInfo upgradetypes.Plan
	lastModTime time.Time
	appArgs     []string
	dbEnv       blockStoreEnv
	cancel      chan bool
	stopCtx     context.Context
	stopCancel  context.CancelFunc
	ticker      *time.Ticker
	wg          sync.WaitGroup

	needsUpdate   bool
	initialized   bool
	disableRecase bool
}

func newUpgradeFileWatcher(cfg *Config, logger log.Logger) (*fileWatcher, error) {
	filename := cfg.UpgradeInfoFilePath()
	if filename == "" {
		return nil, errors.New("filename undefined")
	}

	filenameAbs, err := filepath.Abs(filename)
	if err != nil {
		return nil, fmt.Errorf("invalid path: %s must be a valid file path: %w", filename, err)
	}

	dirname := filepath.Dir(filename)
	if info, err := os.Stat(dirname); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("invalid path: %s must be an existing directory: %w", dirname, err)
	}

	bin, err := cfg.CurrentBin()
	if err != nil {
		return nil, fmt.Errorf("error resolving current binary: %w", err)
	}

	return &fileWatcher{
		logger:        logger,
		daemonHome:    cfg.Home,
		currentBin:    bin,
		filename:      filenameAbs,
		interval:      cfg.PollInterval,
		currentInfo:   upgradetypes.Plan{},
		lastModTime:   time.Time{},
		cancel:        make(chan bool),
		ticker:        time.NewTicker(cfg.PollInterval),
		needsUpdate:   false,
		initialized:   false,
		disableRecase: cfg.DisableRecase,
	}, nil
}

func (fw *fileWatcher) Stop() {
	fw.ticker.Stop()
	close(fw.cancel)
	if fw.stopCancel != nil {
		fw.stopCancel()
	}
	fw.wg.Wait()
}

func (fw *fileWatcher) IsStop() bool {
	select {
	case <-fw.cancel:
		return true
	default:
		return false
	}
}

// MonitorUpdate polls the upgrade file until a pending plan reaches its height.
func (fw *fileWatcher) MonitorUpdate(currentUpgrade upgradetypes.Plan) <-chan struct{} {
	fw.wg.Wait()
	if fw.stopCancel != nil {
		fw.stopCancel()
	}
	fw.ticker.Reset(fw.interval)
	done := make(chan struct{}, 1)
	fw.cancel = make(chan bool)
	fw.stopCtx, fw.stopCancel = context.WithCancel(context.Background())
	fw.needsUpdate = false
	fw.statusWarnAt = time.Time{}

	fw.wg.Add(1)
	go func() {
		defer fw.wg.Done()
		for {
			select {
			case <-fw.ticker.C:
				if fw.IsStop() {
					return
				}
				ready, err := fw.checkUpdate(fw.stopCtx, currentUpgrade, false)
				fw.warnStatusError(err)
				if ready {
					done <- struct{}{}
					return
				}

			case <-fw.cancel:
				return
			}
		}
	}()

	return done
}

// Status fails for a while when the daemon starts, so warn only if it keeps failing.
func (fw *fileWatcher) warnStatusError(err error) {
	now := time.Now()
	switch {
	case err == nil:
		fw.statusWarnAt = time.Time{}
	case fw.statusWarnAt.IsZero():
		fw.statusWarnAt = now.Add(warnInterval)
	case !now.Before(fw.statusWarnAt) && !fw.IsStop():
		fw.logger.Warn("cannot get the block height from the daemon, the pending upgrade cannot be detected", "path", fw.filename, "error", err)
		fw.statusWarnAt = now.Add(warnInterval)
	}
}

func (fw *fileWatcher) planReadError(err error, offline bool) error {
	denied := errors.Is(err, os.ErrPermission)
	if !denied {
		fw.permissionDenied = false
	}
	if errors.Is(err, os.ErrNotExist) {
		fw.planInvalid = false
		return nil
	}
	if offline {
		return fmt.Errorf("cannot use upgrade plan %q: %w", fw.filename, err)
	}
	if denied {
		if !fw.permissionDenied {
			fw.logger.Warn("cannot read upgrade plan, check permissions for the service user", "path", fw.filename, "error", err)
			fw.permissionDenied = true
		}
		return nil
	}
	// The first failure can come from a plan that is still being written.
	if !fw.planInvalid {
		fw.planInvalid = true
		fw.planWarnAt = time.Time{}
	} else if now := time.Now(); !now.Before(fw.planWarnAt) {
		fw.logger.Warn("invalid upgrade plan, the upgrade cannot be detected until it is corrected", "path", fw.filename, "error", err)
		fw.planWarnAt = now.Add(warnInterval)
	}
	return nil
}

func (fw *fileWatcher) checkUpdate(ctx context.Context, currentUpgrade upgradetypes.Plan, offline bool) (bool, error) {
	if fw.needsUpdate {
		return true, nil
	}
	if !offline && fw.IsStop() {
		return false, nil
	}

	stat, err := os.Stat(fw.filename)
	if err != nil {
		return false, fw.planReadError(err, offline)
	}

	// check https://github.com/cosmos/cosmos-sdk/issues/21086
	// If new file is still empty, wait a small amount of time for write to complete
	if stat.Size() == 0 {
		for range 10 {
			if !offline && fw.IsStop() {
				return false, nil
			}
			time.Sleep(2 * time.Millisecond)
			stat, err = os.Stat(fw.filename)
			if err != nil {
				return false, fw.planReadError(err, offline)
			}
			if stat.Size() > 0 {
				break
			}
		}
	}
	if stat.Size() == 0 {
		return false, nil
	}

	// A successful stat alone does not mean read access has returned.
	if !fw.permissionDenied && !stat.ModTime().After(fw.lastModTime) {
		return false, nil
	}

	info, err := parseUpgradeInfoFile(fw.filename, fw.disableRecase)
	if err != nil {
		return false, fw.planReadError(err, offline)
	}
	fw.permissionDenied = false
	fw.planInvalid = false

	if IsSkipUpgradeHeight(fw.appArgs, info) {
		fw.lastModTime = stat.ModTime()
		return false, nil
	}

	if !offline && fw.IsStop() {
		return false, nil
	}

	// A future plan can reuse the running name. Only the applied height is known.
	if !fw.initialized && info.Height <= currentUpgrade.Height && strings.EqualFold(currentUpgrade.Name, info.Name) {
		fw.initialized = true
		fw.currentInfo = currentUpgrade
		fw.lastModTime = stat.ModTime()
		return false, nil
	}
	if fw.initialized && info.Height <= fw.currentInfo.Height {
		return false, nil
	}

	var height int64
	if offline {
		height, err = fw.offlineHeight(ctx)
	} else {
		height, err = fw.statusHeight()
	}
	if err != nil {
		return false, err
	}
	if height < info.Height {
		return false, nil
	}

	if !offline && fw.IsStop() {
		return false, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}

	fw.initialized = true
	fw.currentInfo = info
	fw.lastModTime = stat.ModTime()
	fw.needsUpdate = true
	return true, nil
}

func (fw *fileWatcher) statusHeight() (int64, error) {
	parent := fw.stopCtx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, statusProbeTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, fw.currentBin, "status", "--home", fw.daemonHome) //nolint:gosec // we want to execute the status command
	cmd.WaitDelay = time.Second
	result, err := cmd.Output()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, fmt.Errorf("%w: %w", ctxErr, err)
		}
		return 0, err
	}

	type response struct {
		SyncInfo struct {
			LatestBlockHeight string `json:"latest_block_height"`
		} `json:"sync_info"`
		AnotherCasingSyncInfo struct {
			LatestBlockHeight string `json:"latest_block_height"`
		} `json:"SyncInfo"`
	}

	var resp response
	if err := json.Unmarshal(result, &resp); err != nil {
		return 0, err
	}

	if resp.SyncInfo.LatestBlockHeight != "" {
		return strconv.ParseInt(resp.SyncInfo.LatestBlockHeight, 10, 64)
	} else if resp.AnotherCasingSyncInfo.LatestBlockHeight != "" {
		return strconv.ParseInt(resp.AnotherCasingSyncInfo.LatestBlockHeight, 10, 64)
	}

	return 0, errors.New("latest block height is empty")
}

func parseUpgradeInfoFile(filename string, disableRecase bool) (upgradetypes.Plan, error) {
	f, err := os.ReadFile(filename)
	if err != nil {
		return upgradetypes.Plan{}, err
	}

	if len(f) == 0 {
		return upgradetypes.Plan{}, fmt.Errorf("empty upgrade-info.json in %q", filename)
	}

	var upgradePlan upgradetypes.Plan
	if err := json.Unmarshal(f, &upgradePlan); err != nil {
		return upgradetypes.Plan{}, err
	}

	// required values must be set
	if err := upgradePlan.ValidateBasic(); err != nil {
		return upgradetypes.Plan{}, fmt.Errorf("invalid upgrade-info.json content: %w, got: %v", err, upgradePlan)
	}

	// normalize name to prevent operator error in upgrade name case sensitivity errors.
	upgradePlan.Name = UpgradeName(upgradePlan.Name, disableRecase)

	return upgradePlan, nil
}
