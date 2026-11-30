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
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/cometbft/cometbft/store"
	"github.com/pelletier/go-toml/v2"

	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"
)

var (
	errUntestAble      = errors.New("untestable")
	statusProbeTimeout = 5 * time.Second
)

type fileWatcher struct {
	daemonHome string
	filename   string // full path to a watched file
	interval   time.Duration

	currentBin  string
	currentInfo upgradetypes.Plan
	lastModTime time.Time
	appArgs     []string
	cancel      chan bool
	stopCtx     context.Context
	stopCancel  context.CancelFunc
	ticker      *time.Ticker
	wg          sync.WaitGroup

	needsUpdate   bool
	initialized   bool
	disableRecase bool
}

func newUpgradeFileWatcher(cfg *Config) (*fileWatcher, error) {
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
		return nil, fmt.Errorf("error creating symlink to genesis: %w", err)
	}

	return &fileWatcher{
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

// MonitorUpdate polls the filesystem to check for new upgrade currentInfo.
// currentName is the name of currently running upgrade.  The check is rejected if it finds
// an upgrade with the same name.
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

	fw.wg.Add(1)
	go func() {
		defer fw.wg.Done()
		for {
			select {
			case <-fw.ticker.C:
				if fw.IsStop() {
					return
				}
				if fw.checkUpdate(currentUpgrade, false) {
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

// CheckUpdate reads update plan from file and checks if there is a new update request
// currentName is the name of currently running upgrade. The check is rejected if it finds
// an upgrade with the same name.
func (fw *fileWatcher) CheckUpdate(currentUpgrade upgradetypes.Plan) bool {
	return fw.checkUpdate(currentUpgrade, fw.IsStop())
}

func (fw *fileWatcher) checkUpdate(currentUpgrade upgradetypes.Plan, offline bool) bool {
	if fw.needsUpdate {
		return true
	}
	if !offline && fw.IsStop() {
		return false
	}

	stat, err := os.Stat(fw.filename)
	if err != nil {
		if os.IsNotExist(err) {
			return false
		} else {
			panic(fmt.Errorf("failed to stat upgrade info file: %w", err))
		}
	}

	// check https://github.com/cosmos/cosmos-sdk/issues/21086
	// If new file is still empty, wait a small amount of time for write to complete
	if stat.Size() == 0 {
		for range 10 {
			if !offline && fw.IsStop() {
				return false
			}
			time.Sleep(2 * time.Millisecond)
			stat, err = os.Stat(fw.filename)
			if err != nil {
				if os.IsNotExist(err) {
					return false
				} else {
					panic(fmt.Errorf("failed to stat upgrade info file: %w", err))
				}
			}
			if stat.Size() == 0 {
				break
			}
		}
	}
	if stat.Size() == 0 {
		return false
	}

	// no update if the file already exists and has not been modified
	if !stat.ModTime().After(fw.lastModTime) {
		return false
	}

	info, err := parseUpgradeInfoFile(fw.filename, fw.disableRecase)
	if err != nil {
		panic(fmt.Errorf("failed to parse upgrade info file: %w", err))
	}

	if IsSkipUpgradeHeight(fw.appArgs, info) {
		fw.lastModTime = stat.ModTime()
		return false
	}

	if !offline && fw.IsStop() {
		return false
	}

	// file exist but too early in height
	currentHeight, err := fw.checkHeight(offline)
	if (err != nil || currentHeight < info.Height) && !errors.Is(err, errUntestAble) { // ignore this check for tests
		return false
	}

	if !offline && fw.IsStop() {
		return false
	}

	if !fw.initialized {
		// daemon has restarted
		fw.initialized = true
		fw.currentInfo = info
		fw.lastModTime = stat.ModTime()

		// Heuristic: Daemon has restarted, so we don't know if we successfully
		// downloaded the upgrade or not. So we try to compare the running upgrade
		// name (read from the cosmovisor file) with the upgrade info.
		if !strings.EqualFold(currentUpgrade.Name, fw.currentInfo.Name) {
			fw.needsUpdate = true
			return true
		}
	}

	if info.Height > fw.currentInfo.Height {
		fw.currentInfo = info
		fw.lastModTime = stat.ModTime()
		fw.needsUpdate = true
		return true
	}

	return false
}

// checkHeight checks if the current block height
func (fw *fileWatcher) checkHeight(offline bool) (int64, error) {
	if testing.Testing() { // we cannot test the command in the test environment
		return 0, errUntestAble
	}

	if offline {
		backend, err := fw.dbBackend()
		if err != nil {
			return 0, err
		}
		blockStoreDB, err := dbm.NewDB("blockstore", backend, filepath.Join(fw.daemonHome, "data"))
		if err != nil {
			return 0, err
		}
		defer blockStoreDB.Close()
		return store.NewBlockStore(blockStoreDB).Height(), nil
	}

	return fw.statusHeight()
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
	result, err := cmd.CombinedOutput()
	if err != nil {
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

func (fw *fileWatcher) dbBackend() (dbm.BackendType, error) {
	ctx, cancel := context.WithTimeout(context.Background(), statusProbeTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, fw.currentBin, "config", "get", "config", "db_backend", "--home", fw.daemonHome) //nolint:gosec // we want to execute the config command
	cmd.WaitDelay = time.Second
	result, err := cmd.Output()
	if err != nil {
		result = []byte("goleveldb") // set default value, old version may not have config command
	}
	backend, err := parseDBBackend(result)
	if err != nil {
		return "", fmt.Errorf("parse db_backend output %q: %w", result, err)
	}
	return backend, nil
}

// parseDBBackend extracts the db_backend value from `<daemon> config get config db_backend`.
// Newer SDK versions print it TOML-quoted (e.g. "goleveldb"\n); older ones may print it bare.
func parseDBBackend(out []byte) (dbm.BackendType, error) {
	value := strings.TrimSpace(string(out))
	if value == "" {
		return "", errors.New("empty db_backend value")
	}
	if strings.ContainsAny(value, "\r\n") {
		return "", errors.New("db_backend output spans multiple lines")
	}
	if value[0] == '"' || value[0] == '\'' {
		var doc struct {
			V string `toml:"v"`
		}
		if err := toml.Unmarshal([]byte("v = "+value), &doc); err != nil {
			return "", fmt.Errorf("decode quoted db_backend value: %w", err)
		}
		value = doc.V
	}
	if value == "" {
		return "", errors.New("empty db_backend value")
	}
	if strings.ContainsAny(value, "\r\n") {
		return "", errors.New("db_backend output spans multiple lines")
	}
	return dbm.BackendType(value), nil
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
	if !disableRecase {
		upgradePlan.Name = strings.ToLower(upgradePlan.Name)
	}

	return upgradePlan, nil
}
