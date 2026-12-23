package cosmovisor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	neturl "net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hashicorp/go-getter"

	"cosmossdk.io/log/v2"

	"github.com/cosmos/cosmos-sdk/x/upgrade/plan"
	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"
)

const (
	downloadStagingDirPrefix     = "%download-"
	upgradeBinaryWaitLogInterval = time.Minute
)

var (
	downloadHeaderTimeout   = 30 * time.Second
	downloadIdleTimeout     = 30 * time.Second
	downloadMaxDuration     = 10 * time.Minute
	randomTempPathSegmentRe = regexp.MustCompile(`(%download-|cosmovisor-info-|getter)[0-9]+`)
)

func retryWarnKey(err error) string {
	return randomTempPathSegmentRe.ReplaceAllString(err.Error(), "${1}*")
}

var dirArchiveTypes = map[string]struct{}{
	"tar":     {},
	"tar.bz2": {},
	"tar.gz":  {},
	"tar.xz":  {},
	"tar.zst": {},
	"tbz2":    {},
	"tgz":     {},
	"txz":     {},
	"tzst":    {},
	"zip":     {},
}

var dirArchiveExtensions = []string{
	".tar.gz", ".tar.bz2", ".tar.xz", ".tar.zst",
	".tgz", ".tbz2", ".txz", ".tzst", ".tar", ".zip",
}

// UpgradeBinary makes one attempt to get the binary of the upgrade (using the one on disk or
// downloading it if auto-download is enabled) and switches the current link to the upgrade.
// Call it only when the app does not run, because it modifies the upgrade directories.
func UpgradeBinary(logger log.Logger, cfg *Config, p upgradetypes.Plan) error {
	if err := ensureUpgradeBinary(context.Background(), logger, cfg, p); err != nil {
		return err
	}
	return cfg.SetCurrentUpgrade(p)
}

func waitForUpgradeBinary(ctx context.Context, logger log.Logger, cfg *Config, p upgradetypes.Plan) error {
	if cfg.UpgradeBinRetryInterval <= 0 {
		return ensureUpgradeBinary(ctx, logger, cfg, p)
	}

	var (
		lastReason string
		lastLogged time.Time
	)
	for attempt := 1; ; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		attemptLogger := logger
		if attempt > 1 {
			attemptLogger = log.NewNopLogger()
		}
		err := ensureUpgradeBinary(ctx, attemptLogger, cfg, p)
		if err == nil {
			if attempt > 1 {
				logger.Info("upgrade binary installed after waiting", "upgrade", p.Name)
			}
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}

		reason := retryWarnKey(err)
		if reason != lastReason || time.Since(lastLogged) >= upgradeBinaryWaitLogInterval {
			lastReason, lastLogged = reason, time.Now()
			logger.Warn("upgrade binary not available, waiting for it", "upgrade", p.Name, "retry-interval", cfg.UpgradeBinRetryInterval.String(), "error", err)
		}
		sleepOrDone(ctx, cfg.UpgradeBinRetryInterval)
	}
}

func ensureUpgradeBinary(ctx context.Context, logger log.Logger, cfg *Config, p upgradetypes.Plan) error {
	if cfg.AllowDownloadBinaries {
		return InstallUpgradeBinary(ctx, logger, cfg, p)
	}
	if err := ensureUsableBinary(cfg.UpgradeBin(p.Name)); err != nil {
		return fmt.Errorf("binary not present, downloading disabled: %w", err)
	}
	return nil
}

// InstallUpgradeBinary ensures the binary of the plan is installed in its upgrade directory.
// An existing usable binary is kept without downloading. If the upgrade directory exists
// without a usable binary, an error is returned and the directory is left untouched.
// Downloads are staged in a unique upgrades/%download-* dir and atomically renamed into place only on success.
func InstallUpgradeBinary(ctx context.Context, logger log.Logger, cfg *Config, p upgradetypes.Plan) error {
	return installUpgradeBinary(ctx, logger, cfg, p, false)
}

// PrepareUpgradeBinary downloads the plan's binary even if one is already installed.
// It keeps the installed binary and reports a conflict if the executable bytes differ.
func PrepareUpgradeBinary(ctx context.Context, logger log.Logger, cfg *Config, p upgradetypes.Plan) error {
	return installUpgradeBinary(ctx, logger, cfg, p, true)
}

func installUpgradeBinary(ctx context.Context, logger log.Logger, cfg *Config, p upgradetypes.Plan, verifyExisting bool) (err error) {
	bin := cfg.UpgradeBin(p.Name)
	dir := cfg.UpgradeDir(p.Name)
	useLocal := func() bool {
		if verifyExisting || ensureUsableBinary(bin) != nil {
			return false
		}
		logger.Info("upgrade binary already in place, kept as it is", "name", p.Name, "path", bin)
		return true
	}
	if useLocal() {
		return nil
	}

	existing, err := os.Lstat(dir)
	switch {
	case existing != nil:
		if useLocal() {
			return nil
		}
		if !verifyExisting || !isNonSymlinkRegularFile(bin) {
			return errors.New("upgrade dir already exists, won't overwrite")
		}
	case !os.IsNotExist(err):
		return fmt.Errorf("unhandled error: %w", err)
	}

	binaryURL, err := resolveBinaryURL(ctx, p.Info, cfg.DownloadMustHaveChecksum)
	if err != nil {
		return err
	}

	if err := os.MkdirAll(cfg.BaseUpgradeDir(), 0o755); err != nil {
		return fmt.Errorf("cannot create upgrades dir: %w", err)
	}
	if err := removeStaleTempDirs(cfg.BaseUpgradeDir(), downloadStagingDirPrefix); err != nil {
		return fmt.Errorf("cannot clear download staging dir: %w", err)
	}
	staging, lock, err := createLockedTempDir(logger, cfg.BaseUpgradeDir(), downloadStagingDirPrefix)
	if err != nil {
		return fmt.Errorf("cannot create download staging dir: %w", err)
	}
	defer lock.Close()
	stagingName := filepath.Base(staging)
	defer func() {
		if cleanupErr := removePathInRoot(cfg.BaseUpgradeDir(), stagingName); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("cannot clear download staging dir: %w", cleanupErr))
		}
	}()

	stagedDir := filepath.Join(staging, "upgrade")
	if existing != nil {
		logger.Info("downloading upgrade binary to verify existing file", "path", bin, "url", binaryURL)
	} else {
		logger.Info("no upgrade binary found, beginning to download it", "url", binaryURL)
	}
	if err := downloadUpgrade(ctx, stagedDir, binaryURL, cfg.Name); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if existing == nil {
		renameErr := os.Rename(stagedDir, dir)
		switch {
		case renameErr == nil:
			logger.Info("downloading binary complete")
			return nil
		case useLocal():
			return nil
		case !verifyExisting || !isNonSymlinkRegularFile(bin):
			return fmt.Errorf("cannot install downloaded upgrade: %w", renameErr)
		}
	}

	// A manual install can also arrive while the download is in progress.
	return verifyExistingBinary(ctx, bin, filepath.Join(stagedDir, "bin", cfg.Name))
}

func verifyExistingBinary(ctx context.Context, bin, staged string) error {
	installed, err := os.Open(bin)
	if err != nil {
		return err
	}
	defer installed.Close()
	download, err := os.Open(staged)
	if err != nil {
		return err
	}
	defer download.Close()

	local, err := installed.Stat()
	if err != nil {
		return err
	}
	requested, err := download.Stat()
	if err != nil {
		return err
	}
	match := local.Size() == requested.Size()
	var a, b [32 * 1024]byte
	for remaining := requested.Size(); match && remaining > 0; {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := min(remaining, int64(len(a)))
		if _, err := io.ReadFull(installed, a[:n]); err != nil {
			return err
		}
		if _, err := io.ReadFull(download, b[:n]); err != nil {
			return err
		}
		match = bytes.Equal(a[:n], b[:n])
		remaining -= n
	}
	if !match {
		return fmt.Errorf("existing upgrade binary %q differs from the plan: verify the requested binary and use add-upgrade --force before activation", bin)
	}

	current, err := os.Stat(bin)
	if err != nil {
		return err
	}
	if !os.SameFile(local, current) || local.Size() != current.Size() || !local.ModTime().Equal(current.ModTime()) {
		return fmt.Errorf("upgrade binary %q changed during verification, retry prepare-upgrade", bin)
	}
	// Apply the executable bits only to the file we compared, never to a replacement.
	if mode := current.Mode().Perm(); mode&0o111 != 0o111 {
		return installed.Chmod(mode | 0o111)
	}
	return nil
}

func resolveBinaryURL(ctx context.Context, infoStr string, enforceChecksum bool) (string, error) {
	infoStr = strings.TrimSpace(infoStr)
	if infoStr == "" {
		return "", errors.New("cannot parse upgrade info: plan info must not be blank")
	}

	if _, err := neturl.ParseRequestURI(infoStr); err == nil {
		infoURL := infoStr
		if err := plan.ValidateURL(infoURL, enforceChecksum); err != nil {
			return "", fmt.Errorf("cannot parse upgrade info: %w", err)
		}
		tmpDir, err := os.MkdirTemp("", "cosmovisor-info-*")
		if err != nil {
			return "", fmt.Errorf("cannot parse upgrade info: could not create temp directory: %w", err)
		}
		defer os.RemoveAll(tmpDir)

		tmpFile := filepath.Join(tmpDir, "content")
		if err := newGetterClient(ctx, getter.ClientModeFile, infoURL, tmpFile).Get(); err != nil {
			return "", fmt.Errorf("cannot parse upgrade info: could not download url %q: %w", infoURL, err)
		}
		bz, err := os.ReadFile(tmpFile)
		if err != nil {
			return "", fmt.Errorf("cannot parse upgrade info: could not read downloaded temporary file: %w", err)
		}
		infoStr = strings.TrimSpace(string(bz))
		if infoStr == "" {
			return "", fmt.Errorf("cannot parse upgrade info: no content returned by %q", infoURL)
		}
	}

	var planInfo plan.Info
	if err := json.Unmarshal([]byte(infoStr), &planInfo); err != nil {
		return "", fmt.Errorf("cannot parse upgrade info: could not parse plan info: %w", err)
	}

	binaryURL, err := GetBinaryURL(planInfo.Binaries)
	if err != nil {
		return "", err
	}
	if err := plan.ValidateURL(binaryURL, enforceChecksum); err != nil {
		return "", fmt.Errorf("invalid binary url %q: %w", binaryURL, err)
	}
	return binaryURL, nil
}

func downloadUpgrade(ctx context.Context, staging, binaryURL, daemonName string) error {
	target := filepath.Join(staging, "bin", daemonName)

	if isArchiveURL(binaryURL) {
		if err := newGetterClient(ctx, getter.ClientModeDir, binaryURL, staging).Get(); err != nil {
			return fmt.Errorf("cannot download binary. %w", err)
		}
		fi, err := os.Lstat(staging)
		if err != nil {
			return fmt.Errorf("cannot stat staged upgrade dir: %w", err)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return copyLocalDirBinary(ctx, staging, target, daemonName)
		}
		if fi.IsDir() {
			if err := os.Chmod(staging, 0o755); err != nil {
				return fmt.Errorf("cannot set permissions on staged upgrade dir: %w", err)
			}
		}
		if isNonSymlinkDir(filepath.Join(staging, "bin")) && isNonSymlinkRegularFile(target) {
			if err := ensureUsableBinary(target); err == nil {
				return nil
			}
		}
		rootBin := filepath.Join(staging, daemonName)
		if isNonSymlinkRegularFile(rootBin) {
			if err := ensureUsableBinary(rootBin); err == nil {
				return moveStagedBinary(rootBin, target, daemonName)
			}
		}
		// An archive with a single file can use any name and folder for the binary.
		var files int
		var singleBin string
		err = filepath.WalkDir(staging, func(path string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				files++
				singleBin = path
			}
			return err
		})
		if err == nil && files == 1 && isNonSymlinkRegularFile(singleBin) {
			if err := ensureUsableBinary(singleBin); err == nil {
				return moveStagedBinary(singleBin, target, daemonName)
			}
		}
		return fmt.Errorf("downloaded binary doesn't check out: url %q result does not contain a usable bin/%s or %s file", binaryURL, daemonName, daemonName)
	}

	if err := newGetterClient(ctx, getter.ClientModeFile, binaryURL, target).Get(); err != nil {
		return fmt.Errorf("cannot download binary. %w", err)
	}
	if err := ensureUsableBinary(target); err != nil {
		return fmt.Errorf("downloaded binary doesn't check out: %w", err)
	}
	return nil
}

// FileGetter.Get symlinks local directories; replace the symlink with a staged copy of the binary
// so read-only mounts work and writable source directories are never mutated.
func copyLocalDirBinary(ctx context.Context, staging, target, daemonName string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	srcDir, err := os.Readlink(staging)
	if err != nil {
		return fmt.Errorf("cannot read staged upgrade link: %w", err)
	}
	srcBin := filepath.Join(srcDir, "bin", daemonName)
	if !isNonSymlinkDir(filepath.Join(srcDir, "bin")) || !isNonSymlinkRegularFile(srcBin) {
		srcBin = filepath.Join(srcDir, daemonName)
		if !isNonSymlinkRegularFile(srcBin) {
			return fmt.Errorf("downloaded binary doesn't check out: directory %q does not contain a usable bin/%s or %s file", srcDir, daemonName, daemonName)
		}
	}
	if err := os.Remove(staging); err != nil {
		return fmt.Errorf("cannot replace staged upgrade link: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return fmt.Errorf("could not create bin directory: %w", err)
	}
	in, err := os.Open(srcBin)
	if err != nil {
		return fmt.Errorf("cannot open upgrade binary: %w", err)
	}
	defer in.Close()

	out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("cannot stage upgrade binary: %w", err)
	}
	if _, err := io.Copy(out, ctxReader{ctx: ctx, r: in}); err != nil {
		_ = out.Close()
		return fmt.Errorf("cannot copy upgrade binary: %w", err)
	}
	if err := out.Close(); err != nil {
		return fmt.Errorf("cannot finalize staged upgrade binary: %w", err)
	}
	if err := os.Chmod(target, 0o755); err != nil {
		return fmt.Errorf("cannot set permissions on staged upgrade binary: %w", err)
	}
	return ensureUsableBinary(target)
}

func moveStagedBinary(src, target, daemonName string) error {
	binDir := filepath.Dir(target)
	if fi, err := os.Lstat(binDir); err == nil {
		if !fi.IsDir() {
			return fmt.Errorf("staged bin path %q is not a directory", binDir)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("could not stat bin directory: %w", err)
	}
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		return fmt.Errorf("could not create bin directory: %w", err)
	}
	if err := os.Chmod(binDir, 0o755); err != nil {
		return fmt.Errorf("could not set permissions on bin directory: %w", err)
	}
	if err := os.Rename(src, target); err != nil {
		return fmt.Errorf("could not move %s to the bin directory: %w", daemonName, err)
	}
	return nil
}

func isForcedGetterPrefix(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

func isArchiveURL(rawURL string) bool {
	// Strip go-getter forced-getter prefix (e.g. "s3::https://...") before parsing URL path/query.
	parseTarget := rawURL
	if before, after, ok := strings.Cut(rawURL, "::"); ok && isForcedGetterPrefix(before) {
		if before == "git" || before == "hg" {
			return true
		}
		parseTarget = after
	}
	u, err := neturl.Parse(parseTarget)
	if err != nil {
		return false
	}
	if u.Scheme == "git" || u.Scheme == "hg" {
		return true
	}
	if archiveParam := u.Query().Get("archive"); archiveParam != "" {
		if archiveParam == "false" {
			return false
		}
		_, isDirArchive := dirArchiveTypes[archiveParam]
		return isDirArchive
	}

	pathPart := u.Path
	if before, _, ok := strings.Cut(pathPart, "//"); ok {
		pathPart = before
	}
	for _, ext := range dirArchiveExtensions {
		if strings.HasSuffix(pathPart, ext) {
			return true
		}
	}
	if u.Scheme == "" && (strings.HasPrefix(pathPart, "github.com/") || strings.HasPrefix(pathPart, "gitlab.com/")) {
		return true
	}
	if u.Scheme == "" || u.Scheme == "file" {
		if fi, err := os.Stat(pathPart); err == nil && fi.IsDir() {
			return true
		}
	}
	return false
}

// go-getter's Netrc lookup fails when HOME is unset (distroless/unknown UID) or ~/.netrc is unreadable
// (non-root with HOME=/root), so enable it only when NETRC is set or ~/.netrc can be opened.
func hasNetrcFile() bool {
	if os.Getenv("NETRC") != "" {
		return true
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return false
	}
	name := ".netrc"
	if runtime.GOOS == "windows" {
		name = "_netrc"
	}
	f, err := os.Open(filepath.Join(home, name))
	if err != nil {
		return false
	}
	defer f.Close()
	fi, err := f.Stat()
	return err == nil && !fi.IsDir()
}

func newGetterClient(ctx context.Context, mode getter.ClientMode, src, dst string) *getter.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = downloadHeaderTimeout
	transport.DisableKeepAlives = true

	httpGetter := &getter.HttpGetter{
		Client:                &http.Client{Transport: &idleTimeoutTransport{base: transport, timeout: downloadIdleTimeout}},
		Netrc:                 hasNetrcFile(),
		DoNotCheckHeadFirst:   true,
		XTerraformGetDisabled: true,
		HeadFirstTimeout:      downloadHeaderTimeout,
	}

	getters := map[string]getter.Getter{
		"file":  &getter.FileGetter{Copy: mode == getter.ClientModeFile},
		"git":   &getter.GitGetter{Timeout: downloadMaxDuration},
		"gcs":   &getter.GCSGetter{Timeout: downloadMaxDuration},
		"hg":    &getter.HgGetter{Timeout: downloadMaxDuration},
		"s3":    &getter.S3Getter{Timeout: downloadMaxDuration},
		"http":  httpGetter,
		"https": httpGetter,
	}

	return &getter.Client{
		Ctx:             ctx,
		Mode:            mode,
		DisableSymlinks: true,
		Umask:           0o022,
		Src:             src,
		Dst:             dst,
		Pwd:             dst,
		Getters:         getters,
	}
}

type idleTimeoutTransport struct {
	base    http.RoundTripper
	timeout time.Duration
}

func (t *idleTimeoutTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp == nil || resp.Body == nil || t.timeout <= 0 {
		return resp, err
	}
	resp.Body = &idleTimeoutBody{rc: resp.Body, timeout: t.timeout}
	return resp, nil
}

type idleTimeoutBody struct {
	rc       io.ReadCloser
	timeout  time.Duration
	timedOut atomic.Bool
}

func (b *idleTimeoutBody) Read(p []byte) (int, error) {
	var finished atomic.Bool
	timer := time.AfterFunc(b.timeout, func() {
		if finished.CompareAndSwap(false, true) {
			b.timedOut.Store(true)
			_ = b.rc.Close()
		}
	})
	n, err := b.rc.Read(p)
	readWon := finished.CompareAndSwap(false, true)
	timer.Stop()
	if err != nil && !errors.Is(err, io.EOF) && (!readWon || b.timedOut.Load()) {
		return n, fmt.Errorf("download stalled after %s with no data: %w", b.timeout, err)
	}
	return n, err
}

func (b *idleTimeoutBody) Close() error {
	return b.rc.Close()
}

func isNonSymlinkDir(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir()
}

func isNonSymlinkRegularFile(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}

func ensureUsableBinary(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		_, f := filepath.Split(path)
		return fmt.Errorf("%s is not a regular file", f)
	}
	if info.Size() == 0 {
		return fmt.Errorf("%s is empty", filepath.Base(path))
	}

	return plan.EnsureBinary(path)
}

func GetBinaryURL(binaries plan.BinaryDownloadURLMap) (string, error) {
	url, ok := binaries[OSArch()]
	if !ok {
		url, ok = binaries["any"]
	}
	if !ok {
		return "", fmt.Errorf("cannot find binary for os/arch: neither %s, nor any", OSArch())
	}

	return url, nil
}

func OSArch() string {
	return fmt.Sprintf("%s/%s", runtime.GOOS, runtime.GOARCH)
}
