//go:build linux || darwin

package cosmovisor_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"cosmossdk.io/log/v2"

	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"

	"github.com/xrplevm/xrplevm-cosmovisor"
)

const waitLogLine = "upgrade binary not available, waiting for it"

type launchResult struct {
	doUpgrade bool
	err       error
}

func prepareWaitConfig(t *testing.T) *cosmovisor.Config {
	t.Helper()
	cfg := prepareConfig(t, filepath.Join(workDir, "testdata/wait"), cosmovisor.Config{
		Name:             "autod",
		PollInterval:     15 * time.Millisecond,
		UnsafeSkipBackup: true,
	})
	addStatusCommand(t, cfg.GenesisBin(), 49)
	return cfg
}

func launchWaitFixture(t *testing.T, ctx context.Context, cfg *cosmovisor.Config, logger log.Logger, binaryURL string) <-chan launchResult {
	t.Helper()
	launcher, err := cosmovisor.NewLauncher(logger, cfg)
	require.NoError(t, err)

	result := make(chan launchResult, 1)
	go func() {
		doUpgrade, err := launcher.RunContext(ctx, []string{cfg.UpgradeInfoFilePath(), binaryURL}, nil, newBuffer(), newBuffer())
		result <- launchResult{doUpgrade, err}
	}()
	return result
}

func requireLaunchResult(t *testing.T, result <-chan launchResult) launchResult {
	t.Helper()
	select {
	case res := <-result:
		return res
	case <-time.After(10 * time.Second):
		require.FailNow(t, "the launcher did not return")
		return launchResult{}
	}
}

type upgradeBinaryServer struct {
	*httptest.Server

	m       sync.Mutex
	content []byte
	gets    int
}

func newUpgradeBinaryServer(t *testing.T) *upgradeBinaryServer {
	t.Helper()
	s := &upgradeBinaryServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.m.Lock()
		defer s.m.Unlock()
		if r.Method == http.MethodGet {
			s.gets++
		}
		if s.content == nil {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(s.content)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *upgradeBinaryServer) publish(content []byte) {
	s.m.Lock()
	defer s.m.Unlock()
	s.content = content
	s.gets = 0
}

func (s *upgradeBinaryServer) getCount() int {
	s.m.Lock()
	defer s.m.Unlock()
	return s.gets
}

func buildTarGzArchive(t *testing.T, binContent []byte) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "bin/", Typeflag: tar.TypeDir, Mode: 0o755}))
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "bin/autod", Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(binContent))}))
	_, err := tw.Write(binContent)
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	sum := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), "sha256:" + hex.EncodeToString(sum[:])
}

func TestLaunchProcessWaitsForUpgradeBinaryDownload(t *testing.T) {
	rawBin, err := os.ReadFile(filepath.Join(workDir, "testdata/repo/raw_binary/autod"))
	require.NoError(t, err)
	zipFile, err := os.ReadFile(filepath.Join(workDir, "testdata/repo/chain3-zip_dir/autod.zip"))
	require.NoError(t, err)
	zipBin, err := os.ReadFile(filepath.Join(workDir, "testdata/repo/chain3-zip_dir/bin/autod"))
	require.NoError(t, err)
	tarFile, tarSum := buildTarGzArchive(t, rawBin)

	for name, tc := range map[string]struct {
		urlPath string
		file    []byte
		binary  []byte
	}{
		"raw binary": {
			urlPath: "/autod?checksum=sha256:e6bc7851600a2a9917f7bf88eb7bdee1ec162c671101485690b4deb089077b0d",
			file:    rawBin,
			binary:  rawBin,
		},
		"zip archive": {
			urlPath: "/autod.zip?checksum=sha256:8951f52a0aea8617de0ae459a20daf704c29d259c425e60d520e363df0f166b4",
			file:    zipFile,
			binary:  zipBin,
		},
		"tar.gz archive": {
			urlPath: "/node_v2.tar.gz?checksum=" + tarSum,
			file:    tarFile,
			binary:  rawBin,
		},
	} {
		t.Run(name, func(t *testing.T) {
			backupDir := t.TempDir()
			cfg := prepareWaitConfig(t)
			cfg.AllowDownloadBinaries = true
			cfg.DownloadMustHaveChecksum = true
			cfg.UpgradeBinRetryInterval = 10 * time.Millisecond
			cfg.UnsafeSkipBackup = false
			cfg.DataBackupPath = backupDir

			server := newUpgradeBinaryServer(t)
			logs := newBuffer()
			result := launchWaitFixture(t, context.Background(), cfg, log.NewLogger(logs).With(log.ModuleKey, "cosmovisor"), server.URL+tc.urlPath)

			require.Eventually(t, func() bool {
				return server.getCount() >= 3
			}, 5*time.Second, 5*time.Millisecond)
			require.Equal(t, 1, strings.Count(logs.String(), waitLogLine), "the same 404 error is logged once")
			require.Equal(t, 1, strings.Count(logs.String(), "no upgrade binary found, beginning to download it"), "retries must not spam INFO logs")
			require.Contains(t, logs.String(), "404")
			require.NoDirExists(t, cfg.UpgradeDir("chain2"))
			backups, err := os.ReadDir(backupDir)
			require.NoError(t, err)
			require.Empty(t, backups, "backup must not run while waiting for the binary")

			server.publish([]byte("not the published file"))
			require.Eventually(t, func() bool {
				return server.getCount() >= 3 && strings.Contains(logs.String(), "Checksums did not match")
			}, 5*time.Second, 5*time.Millisecond)
			require.Equal(t, 2, strings.Count(logs.String(), waitLogLine), "the same checksum mismatch is logged once")
			require.NoDirExists(t, cfg.UpgradeDir("chain2"))
			requireCurrentBin(t, cfg, cfg.GenesisBin())

			server.publish(tc.file)
			res := requireLaunchResult(t, result)
			require.NoError(t, res.err)
			require.True(t, res.doUpgrade)

			installed, err := os.ReadFile(cfg.UpgradeBin("chain2"))
			require.NoError(t, err)
			require.Equal(t, tc.binary, installed)
			requireCurrentBin(t, cfg, cfg.UpgradeBin("chain2"))
			backups, err = os.ReadDir(backupDir)
			require.NoError(t, err)
			require.Len(t, backups, 1, "backup runs once after the binary is installed")
		})
	}
}

func TestLaunchProcessWaitsForUpgradeBinaryOnDisk(t *testing.T) {
	cfg := prepareWaitConfig(t)
	cfg.UpgradeBinRetryInterval = 10 * time.Millisecond
	binary, err := os.ReadFile(filepath.Join(workDir, "testdata/repo/raw_binary/autod"))
	require.NoError(t, err)

	logs := newBuffer()
	result := launchWaitFixture(t, context.Background(), cfg, log.NewLogger(logs).With(log.ModuleKey, "cosmovisor"), "")

	require.Eventually(t, func() bool {
		return strings.Contains(logs.String(), waitLogLine)
	}, 5*time.Second, 5*time.Millisecond)
	requireCurrentBin(t, cfg, cfg.GenesisBin())

	upgradeBin := cfg.UpgradeBin("chain2")
	require.NoError(t, os.MkdirAll(filepath.Dir(upgradeBin), 0o755))
	require.NoError(t, os.WriteFile(upgradeBin+".tmp", binary, 0o600))
	require.NoError(t, os.Rename(upgradeBin+".tmp", upgradeBin))

	res := requireLaunchResult(t, result)
	require.NoError(t, res.err)
	require.True(t, res.doUpgrade)
	requireCurrentBin(t, cfg, upgradeBin)
}

func TestLaunchProcessCancelDuringUpgradeBinaryWait(t *testing.T) {
	cfg := prepareWaitConfig(t)
	cfg.UpgradeBinRetryInterval = 5 * time.Second

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	logs := newBuffer()
	result := launchWaitFixture(t, ctx, cfg, log.NewLogger(logs).With(log.ModuleKey, "cosmovisor"), "")

	require.Eventually(t, func() bool {
		return strings.Contains(logs.String(), waitLogLine)
	}, 5*time.Second, 5*time.Millisecond)

	start := time.Now()
	cancel()
	res := requireLaunchResult(t, result)
	require.Less(t, time.Since(start), 2*time.Second, "cancel must wake up wait loop immediately")
	require.NoError(t, res.err)
	require.False(t, res.doUpgrade)
	requireCurrentBin(t, cfg, cfg.GenesisBin())
}

func TestLaunchProcessDoesNotRetrySwitchToUpgrade(t *testing.T) {
	cfg := prepareWaitConfig(t)
	cfg.UpgradeBinRetryInterval = 10 * time.Millisecond
	binary, err := os.ReadFile(filepath.Join(workDir, "testdata/repo/raw_binary/autod"))
	require.NoError(t, err)

	upgradeBin := cfg.UpgradeBin("chain2")
	require.NoError(t, os.MkdirAll(filepath.Dir(upgradeBin), 0o755))
	require.NoError(t, os.WriteFile(upgradeBin, binary, 0o600))
	require.NoError(t, os.Mkdir(filepath.Join(cfg.UpgradeDir("chain2"), upgradetypes.UpgradeInfoFilename), 0o755))

	logs := newBuffer()
	result := launchWaitFixture(t, context.Background(), cfg, log.NewLogger(logs).With(log.ModuleKey, "cosmovisor"), "")

	res := requireLaunchResult(t, result)
	require.ErrorContains(t, res.err, upgradetypes.UpgradeInfoFilename)
	require.False(t, res.doUpgrade)
	require.NotContains(t, logs.String(), waitLogLine)
	requireCurrentBin(t, cfg, cfg.GenesisBin())
}

func TestLaunchProcessWithoutUpgradeBinaryRetry(t *testing.T) {
	cfg := prepareWaitConfig(t)

	logs := newBuffer()
	result := launchWaitFixture(t, context.Background(), cfg, log.NewLogger(logs).With(log.ModuleKey, "cosmovisor"), "")

	res := requireLaunchResult(t, result)
	require.ErrorContains(t, res.err, "binary not present, downloading disabled")
	require.False(t, res.doUpgrade)
	require.NotContains(t, logs.String(), waitLogLine)
	requireCurrentBin(t, cfg, cfg.GenesisBin())
}
