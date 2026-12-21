package cosmovisor

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/go-getter"
	"github.com/stretchr/testify/require"

	"cosmossdk.io/log/v2"

	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"
)

func TestDownloadTimeoutsAndCancel(t *testing.T) {
	origHeader, origIdle := downloadHeaderTimeout, downloadIdleTimeout
	downloadHeaderTimeout = 100 * time.Millisecond
	downloadIdleTimeout = 100 * time.Millisecond
	t.Cleanup(func() {
		downloadHeaderTimeout = origHeader
		downloadIdleTimeout = origIdle
	})

	t.Run("stalled response headers time out", func(t *testing.T) {
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer func() {
			close(release)
			srv.Close()
		}()

		cfg := &Config{Home: t.TempDir(), Name: "autod", AllowDownloadBinaries: true}
		p := upgradetypes.Plan{
			Name: "v1",
			Info: fmt.Sprintf(`{"binaries":{"%s":"%s/autod"}}`, OSArch(), srv.URL),
		}
		start := time.Now()
		err := InstallUpgradeBinary(context.Background(), log.NewTestLogger(t), cfg, p)
		require.Error(t, err)
		require.Less(t, time.Since(start), 2*time.Second)
		entries, readErr := os.ReadDir(cfg.BaseUpgradeDir())
		require.NoError(t, readErr)
		require.Empty(t, entries)
	})

	t.Run("stalled response body times out", func(t *testing.T) {
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "1024")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("partial"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer func() {
			close(release)
			srv.Close()
		}()

		cfg := &Config{Home: t.TempDir(), Name: "autod", AllowDownloadBinaries: true}
		p := upgradetypes.Plan{
			Name: "v1",
			Info: fmt.Sprintf(`{"binaries":{"%s":"%s/autod"}}`, OSArch(), srv.URL),
		}
		start := time.Now()
		err := InstallUpgradeBinary(context.Background(), log.NewTestLogger(t), cfg, p)
		require.ErrorContains(t, err, "download stalled")
		require.Less(t, time.Since(start), 2*time.Second)
		entries, readErr := os.ReadDir(cfg.BaseUpgradeDir())
		require.NoError(t, readErr)
		require.Empty(t, entries)
	})

	t.Run("slow response body that makes progress completes", func(t *testing.T) {
		origMax := downloadMaxDuration
		downloadMaxDuration = 200 * time.Millisecond
		downloadIdleTimeout = 5 * time.Second
		t.Cleanup(func() { downloadMaxDuration = origMax })

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			for range 10 {
				_, _ = w.Write([]byte("data"))
				w.(http.Flusher).Flush()
				time.Sleep(50 * time.Millisecond)
			}
		}))
		defer srv.Close()

		cfg := &Config{Home: t.TempDir(), Name: "autod", AllowDownloadBinaries: true}
		p := upgradetypes.Plan{
			Name: "v1",
			Info: fmt.Sprintf(`{"binaries":{"%s":"%s/autod"}}`, OSArch(), srv.URL),
		}
		require.NoError(t, InstallUpgradeBinary(context.Background(), log.NewTestLogger(t), cfg, p))
	})

	t.Run("context cancel aborts in-flight download and cleans staging", func(t *testing.T) {
		downloadHeaderTimeout = 5 * time.Second
		downloadIdleTimeout = 5 * time.Second

		started := make(chan struct{}, 1)
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer func() {
			close(release)
			srv.Close()
		}()

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-started
			cancel()
		}()

		cfg := &Config{Home: t.TempDir(), Name: "autod", AllowDownloadBinaries: true}
		p := upgradetypes.Plan{
			Name: "v1",
			Info: fmt.Sprintf(`{"binaries":{"%s":"%s/autod"}}`, OSArch(), srv.URL),
		}
		start := time.Now()
		err := InstallUpgradeBinary(ctx, log.NewTestLogger(t), cfg, p)
		require.ErrorIs(t, err, context.Canceled)
		require.Less(t, time.Since(start), 2*time.Second)
		entries, readErr := os.ReadDir(cfg.BaseUpgradeDir())
		require.NoError(t, readErr)
		require.Empty(t, entries)
	})
}

func TestInstallUpgradeBinaryConcurrentSameTarget(t *testing.T) {
	binData := []byte("#!/bin/sh\necho ok\n")
	sum := sha256.Sum256(binData)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(25 * time.Millisecond)
		_, _ = w.Write(binData)
	}))
	defer srv.Close()

	cfg := &Config{Home: t.TempDir(), Name: "autod", AllowDownloadBinaries: true, DownloadMustHaveChecksum: true}
	p := upgradetypes.Plan{
		Name: "v1",
		Info: fmt.Sprintf(`{"binaries":{"%s":"%s/autod?checksum=sha256:%s"}}`, OSArch(), srv.URL, hex.EncodeToString(sum[:])),
	}

	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- InstallUpgradeBinary(context.Background(), log.NewNopLogger(), cfg, p)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	installed, err := os.ReadFile(cfg.UpgradeBin("v1"))
	require.NoError(t, err)
	require.Equal(t, binData, installed)
	entries, err := os.ReadDir(cfg.BaseUpgradeDir())
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "v1", entries[0].Name())
}

func TestHelperInstallUpgradeBinaryNetrc(t *testing.T) {
	url := os.Getenv("COSMOVISOR_NETRC_TEST_URL")
	if url == "" {
		return
	}
	cfg := &Config{Home: os.Getenv("COSMOVISOR_NETRC_TEST_HOME"), Name: "autod", AllowDownloadBinaries: true}
	p := upgradetypes.Plan{Name: "v1", Info: fmt.Sprintf(`{"binaries":{"%s":"%s"}}`, OSArch(), url)}
	require.NoError(t, InstallUpgradeBinary(context.Background(), log.NewNopLogger(), cfg, p))
}

func TestInstallUpgradeBinaryNetrcInContainerEnvs(t *testing.T) {
	binData := []byte("#!/bin/sh\necho ok\n")
	var authHeader atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader.Store(r.Header.Get("Authorization"))
		_, _ = w.Write(binData)
	}))
	defer srv.Close()

	parsed, err := neturl.Parse(srv.URL)
	require.NoError(t, err)
	exe, err := os.Executable()
	require.NoError(t, err)

	runSubprocess := func(t *testing.T, extraEnv ...string) {
		t.Helper()
		daemonHome := t.TempDir()
		cmd := exec.Command(exe, "-test.run=^TestHelperInstallUpgradeBinaryNetrc$")
		cmd.Env = append([]string{
			"COSMOVISOR_NETRC_TEST_URL=" + srv.URL + "/autod",
			"COSMOVISOR_NETRC_TEST_HOME=" + daemonHome,
			"TMPDIR=" + os.TempDir(),
		}, extraEnv...)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "subprocess output:\n%s", string(out))
		installed, err := os.ReadFile(filepath.Join(daemonHome, "cosmovisor", "upgrades", "v1", "bin", "autod"))
		require.NoError(t, err)
		require.Equal(t, binData, installed)
	}

	t.Run("unset HOME with empty PATH succeeds", func(t *testing.T) {
		authHeader.Store("")
		runSubprocess(t, "HOME=", "NETRC=", "PATH=")
		require.Empty(t, authHeader.Load())
	})

	t.Run("unreadable HOME succeeds", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root ignores directory permissions")
		}
		unreadable := t.TempDir()
		require.NoError(t, os.Chmod(unreadable, 0o000))
		t.Cleanup(func() { _ = os.Chmod(unreadable, 0o700) })
		authHeader.Store("")
		runSubprocess(t, "HOME="+unreadable, "NETRC=")
		require.Empty(t, authHeader.Load())
	})

	t.Run("unreadable .netrc in searchable HOME succeeds", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root ignores file permissions")
		}
		home := t.TempDir()
		netrcPath := filepath.Join(home, ".netrc")
		require.NoError(t, os.WriteFile(netrcPath, []byte("machine example.com login a password b\n"), 0o600))
		require.NoError(t, os.Chmod(netrcPath, 0o000))
		t.Cleanup(func() { _ = os.Chmod(netrcPath, 0o600) })
		authHeader.Store("")
		runSubprocess(t, "HOME="+home, "NETRC=")
		require.Empty(t, authHeader.Load())
	})

	t.Run("explicit NETRC sends basic auth", func(t *testing.T) {
		netrcPath := filepath.Join(t.TempDir(), ".netrc")
		content := fmt.Sprintf("machine %s login alice password secret\n", parsed.Host)
		require.NoError(t, os.WriteFile(netrcPath, []byte(content), 0o600))
		authHeader.Store("")
		runSubprocess(t, "HOME=", "PATH=", "NETRC="+netrcPath)
		require.NotEmpty(t, authHeader.Load())
	})
}

type delayedEOFReader struct {
	closedCh chan struct{}
	closed   atomic.Bool
}

func (r *delayedEOFReader) Read(p []byte) (int, error) {
	<-r.closedCh
	p[0] = 'x'
	return 1, io.EOF
}

func (r *delayedEOFReader) Close() error {
	if r.closed.CompareAndSwap(false, true) {
		close(r.closedCh)
	}
	return nil
}

func TestIdleTimeoutBodyCleanEOFAcrossTimeout(t *testing.T) {
	reader := &delayedEOFReader{closedCh: make(chan struct{})}
	body := &idleTimeoutBody{
		rc:      reader,
		timeout: 5 * time.Millisecond,
	}
	buf := make([]byte, 8)
	n, err := body.Read(buf)
	require.Equal(t, 1, n)
	require.ErrorIs(t, err, io.EOF)
	require.True(t, reader.closed.Load())
}

func TestIsArchiveURL(t *testing.T) {
	cases := []struct {
		url    string
		expect bool
	}{
		{url: "https://example.com/node_v1.tar.gz", expect: true},
		{url: "https://example.com/node_v1.tar.gz?note=a::b&checksum=sha256:abc", expect: true},
		{url: "s3::https://example.com/node_v1.tar.gz", expect: true},
		{url: "https://example.com/node_v1.TAR.GZ", expect: false},
		{url: "https://example.com/raw?archive=tar.gz", expect: true},
		{url: "https://example.com/node_v1.tar.gz?archive=false", expect: false},
		{url: "https://example.com/exrpd?checksum=sha256:abc", expect: false},
		{url: "git::http://example.com/repo.git", expect: true},
		{url: "git::https://example.com/repo.git?ref=v1", expect: true},
		{url: "hg::https://example.com/repo", expect: true},
		{url: "git://example.com/repo.git", expect: true},
		{url: "github.com/org/repo", expect: true},
		{url: "gitlab.com/org/repo", expect: true},
	}
	for _, tc := range cases {
		t.Run(tc.url, func(t *testing.T) {
			require.Equal(t, tc.expect, isArchiveURL(tc.url))
		})
	}
}

func TestInstallUpgradeBinaryLocalDir(t *testing.T) {
	binData := []byte("#!/bin/sh\necho localdir\n")

	for _, withScheme := range []bool{true, false} {
		name := "bare path"
		if withScheme {
			name = "file scheme"
		}
		t.Run(name, func(t *testing.T) {
			srcDir := t.TempDir()
			binDir := filepath.Join(srcDir, "bin")
			require.NoError(t, os.MkdirAll(binDir, 0o755))
			srcBin := filepath.Join(binDir, "autod")
			require.NoError(t, os.WriteFile(srcBin, binData, 0o600))
			require.NoError(t, os.Chmod(srcBin, 0o755))

			rawURL := srcDir
			if withScheme {
				rawURL = "file://" + srcDir
			}
			cfg := &Config{Home: t.TempDir(), Name: "autod", AllowDownloadBinaries: true}
			p := upgradetypes.Plan{
				Name: "v1",
				Info: fmt.Sprintf(`{"binaries":{"%s":%q}}`, OSArch(), rawURL),
			}
			require.NoError(t, InstallUpgradeBinary(context.Background(), log.NewNopLogger(), cfg, p))

			installed, err := os.ReadFile(cfg.UpgradeBin("v1"))
			require.NoError(t, err)
			require.Equal(t, binData, installed)

			entries, err := os.ReadDir(cfg.BaseUpgradeDir())
			require.NoError(t, err)
			require.Len(t, entries, 1)
			require.Equal(t, "v1", entries[0].Name())
		})
	}

	t.Run("read-only dir with root binary does not mutate source and allows SetCurrentUpgrade", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root ignores directory permissions")
		}
		srcDir := t.TempDir()
		srcBin := filepath.Join(srcDir, "autod")
		require.NoError(t, os.WriteFile(srcBin, binData, 0o600))
		require.NoError(t, os.Chmod(srcBin, 0o555))
		require.NoError(t, os.Chmod(srcDir, 0o555))
		t.Cleanup(func() {
			_ = os.Chmod(srcDir, 0o755)
			_ = os.Chmod(srcBin, 0o600)
		})

		cfg := &Config{Home: t.TempDir(), Name: "autod", AllowDownloadBinaries: true}
		p := upgradetypes.Plan{
			Name:   "v1",
			Height: 10,
			Info:   fmt.Sprintf(`{"binaries":{"%s":%q}}`, OSArch(), "file://"+srcDir),
		}
		require.NoError(t, InstallUpgradeBinary(context.Background(), log.NewNopLogger(), cfg, p))
		require.NoError(t, cfg.SetCurrentUpgrade(p))
		require.FileExists(t, srcBin, "source binary must remain untouched")
		require.NoFileExists(t, filepath.Join(srcDir, upgradetypes.UpgradeInfoFilename))
	})
}

func TestDownloadStagingKeepsLockedDir(t *testing.T) {
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	oldTime := time.Now().Add(-24 * time.Hour)
	binData := []byte("#!/bin/sh\necho oldtar\n")
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755, ModTime: oldTime}))
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "./bin/", Typeflag: tar.TypeDir, Mode: 0o755, ModTime: oldTime}))
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "./bin/autod", Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(binData)), ModTime: oldTime}))
	_, err := tw.Write(binData)
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())

	archivePath := filepath.Join(t.TempDir(), "old.tar.gz")
	require.NoError(t, os.WriteFile(archivePath, archive.Bytes(), 0o600))

	cfg := &Config{Home: t.TempDir(), Name: "autod", AllowDownloadBinaries: true}
	require.NoError(t, os.MkdirAll(cfg.BaseUpgradeDir(), 0o755))
	staging, lock, err := createLockedTempDir(log.NewTestLogger(t), cfg.BaseUpgradeDir(), downloadStagingDirPrefix)
	require.NoError(t, err)
	defer lock.Close()
	stagedDir := filepath.Join(staging, "upgrade")

	require.NoError(t, downloadUpgrade(context.Background(), stagedDir, archivePath, cfg.Name))
	require.NoError(t, os.Chtimes(staging, oldTime, oldTime))
	require.NoError(t, removeStaleTempDirs(cfg.BaseUpgradeDir(), downloadStagingDirPrefix))
	require.FileExists(t, filepath.Join(stagedDir, "bin", "autod"))
}

func TestInstallUpgradeBinaryConcurrentStaleStagingSweep(t *testing.T) {
	binData := []byte("#!/bin/sh\necho ok\n")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(binData)
	}))
	defer srv.Close()

	oldTime := time.Now().Add(-time.Hour)
	for iter := range 10 {
		cfg := &Config{Home: t.TempDir(), Name: "autod", AllowDownloadBinaries: true}
		for s := range 4 {
			staleBinDir := filepath.Join(cfg.BaseUpgradeDir(), fmt.Sprintf("%s%d", downloadStagingDirPrefix, s), "upgrade", "bin")
			require.NoError(t, os.MkdirAll(staleBinDir, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(staleBinDir, "autod"), binData, 0o600))
			staleRoot := filepath.Join(cfg.BaseUpgradeDir(), fmt.Sprintf("%s%d", downloadStagingDirPrefix, s))
			require.NoError(t, os.Chtimes(staleRoot, oldTime, oldTime))
		}
		p := upgradetypes.Plan{
			Name: "v1",
			Info: fmt.Sprintf(`{"binaries":{"%s":"%s/autod"}}`, OSArch(), srv.URL),
		}

		var wg sync.WaitGroup
		errs := make(chan error, 8)
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs <- InstallUpgradeBinary(context.Background(), log.NewNopLogger(), cfg, p)
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			require.NoError(t, err, "iter %d", iter)
		}
	}
}

func TestInstallUpgradeBinarySingleFileArchiveRenamed(t *testing.T) {
	binData := []byte("#!/bin/sh\necho renamed\n")

	for _, name := range []string{"autod-v2-linux-amd64", "build/autod"} {
		t.Run("tar.gz single binary "+name, func(t *testing.T) {
			var archive bytes.Buffer
			gz := gzip.NewWriter(&archive)
			tw := tar.NewWriter(gz)
			require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(binData))}))
			_, err := tw.Write(binData)
			require.NoError(t, err)
			require.NoError(t, tw.Close())
			require.NoError(t, gz.Close())

			archivePath := filepath.Join(t.TempDir(), "release.tar.gz")
			require.NoError(t, os.WriteFile(archivePath, archive.Bytes(), 0o600))

			cfg := &Config{Home: t.TempDir(), Name: "autod", AllowDownloadBinaries: true}
			p := upgradetypes.Plan{Name: "v2", Info: fmt.Sprintf(`{"binaries":{"%s":%q}}`, OSArch(), archivePath)}
			require.NoError(t, InstallUpgradeBinary(context.Background(), log.NewNopLogger(), cfg, p))

			installed, err := os.ReadFile(cfg.UpgradeBin("v2"))
			require.NoError(t, err)
			require.Equal(t, binData, installed)
		})
	}

	t.Run("zip single renamed binary", func(t *testing.T) {
		var archive bytes.Buffer
		zw := zip.NewWriter(&archive)
		w, err := zw.Create("autod-v2-linux-amd64")
		require.NoError(t, err)
		_, err = w.Write(binData)
		require.NoError(t, err)
		require.NoError(t, zw.Close())

		archivePath := filepath.Join(t.TempDir(), "release.zip")
		require.NoError(t, os.WriteFile(archivePath, archive.Bytes(), 0o600))

		cfg := &Config{Home: t.TempDir(), Name: "autod", AllowDownloadBinaries: true}
		p := upgradetypes.Plan{Name: "v2", Info: fmt.Sprintf(`{"binaries":{"%s":%q}}`, OSArch(), archivePath)}
		require.NoError(t, InstallUpgradeBinary(context.Background(), log.NewNopLogger(), cfg, p))

		installed, err := os.ReadFile(cfg.UpgradeBin("v2"))
		require.NoError(t, err)
		require.Equal(t, binData, installed)
	})
}

func TestDownloadHardeningFlags(t *testing.T) {
	t.Run("disables keep-alives on HTTP downloads", func(t *testing.T) {
		var sawClose atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sawClose.Store(r.Close)
			_, _ = w.Write([]byte("#!/bin/sh\necho ok\n"))
		}))
		defer srv.Close()

		cfg := &Config{Home: t.TempDir(), Name: "autod", AllowDownloadBinaries: true}
		p := upgradetypes.Plan{Name: "v1", Info: fmt.Sprintf(`{"binaries":{"%s":"%s/autod"}}`, OSArch(), srv.URL)}
		require.NoError(t, InstallUpgradeBinary(context.Background(), log.NewNopLogger(), cfg, p))
		require.True(t, sawClose.Load(), "HTTP client must send Connection: close")
	})

	t.Run("ignores X-Terraform-Get redirect header", func(t *testing.T) {
		var redirectHits atomic.Int32
		redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			redirectHits.Add(1)
			_, _ = w.Write([]byte("#!/bin/sh\necho redirected\n"))
		}))
		defer redirectSrv.Close()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Terraform-Get", redirectSrv.URL+"/autod")
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		dst := filepath.Join(t.TempDir(), "out")
		require.NoError(t, newGetterClient(context.Background(), getter.ClientModeDir, srv.URL, dst).Get())
		require.Zero(t, redirectHits.Load(), "X-Terraform-Get redirect must be disabled")
	})

	t.Run("rejects symlinks during subdir copy", func(t *testing.T) {
		srcDir := t.TempDir()
		subDir := filepath.Join(srcDir, "sub")
		require.NoError(t, os.MkdirAll(subDir, 0o755))
		binPath := filepath.Join(subDir, "autod")
		require.NoError(t, os.WriteFile(binPath, []byte("#!/bin/sh\necho ok\n"), 0o600))
		require.NoError(t, os.Chmod(binPath, 0o755))

		cfg := &Config{Home: t.TempDir(), Name: "autod", AllowDownloadBinaries: true}
		p := upgradetypes.Plan{Name: "v1", Info: fmt.Sprintf(`{"binaries":{"%s":%q}}`, OSArch(), "file://"+srcDir+"//sub")}
		err := InstallUpgradeBinary(context.Background(), log.NewNopLogger(), cfg, p)
		require.ErrorIs(t, err, getter.ErrSymlinkCopy)
	})

	t.Run("rejects symlinked binary inside local dir", func(t *testing.T) {
		outside := filepath.Join(t.TempDir(), "real-autod")
		require.NoError(t, os.WriteFile(outside, []byte("#!/bin/sh\necho ok\n"), 0o600))
		require.NoError(t, os.Chmod(outside, 0o755))

		srcDir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(srcDir, "bin"), 0o755))
		require.NoError(t, os.Symlink(outside, filepath.Join(srcDir, "bin", "autod")))

		cfg := &Config{Home: t.TempDir(), Name: "autod", AllowDownloadBinaries: true}
		p := upgradetypes.Plan{Name: "v1", Info: fmt.Sprintf(`{"binaries":{"%s":%q}}`, OSArch(), "file://"+srcDir)}
		err := InstallUpgradeBinary(context.Background(), log.NewNopLogger(), cfg, p)
		require.ErrorContains(t, err, "downloaded binary doesn't check out")
		require.NoFileExists(t, cfg.UpgradeBin("v1"))
	})

	t.Run("sets downloadMaxDuration timeout on non-HTTP getters", func(t *testing.T) {
		client := newGetterClient(context.Background(), getter.ClientModeFile, "https://example.com/autod", t.TempDir())
		require.Equal(t, downloadMaxDuration, client.Getters["git"].(*getter.GitGetter).Timeout)
		require.Equal(t, downloadMaxDuration, client.Getters["hg"].(*getter.HgGetter).Timeout)
		require.Equal(t, downloadMaxDuration, client.Getters["s3"].(*getter.S3Getter).Timeout)
		require.Equal(t, downloadMaxDuration, client.Getters["gcs"].(*getter.GCSGetter).Timeout)
	})
}

func TestCopyLocalDirBinaryRespectsCancel(t *testing.T) {
	srcDir := t.TempDir()
	srcBin := filepath.Join(srcDir, "autod")
	require.NoError(t, os.WriteFile(srcBin, []byte("#!/bin/sh\necho ok\n"), 0o600))

	staging := filepath.Join(t.TempDir(), "upgrade")
	require.NoError(t, os.Symlink(srcDir, staging))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := copyLocalDirBinary(ctx, staging, filepath.Join(staging, "bin", "autod"), "autod")
	require.ErrorIs(t, err, context.Canceled)
}

func TestWaitForUpgradeBinaryDedupsBadTarAndInfoURL(t *testing.T) {
	const warnMsg = "upgrade binary not available, waiting for it"

	t.Run("tar.gz returning HTML 200 without checksum logs one WARN", func(t *testing.T) {
		var gets atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gets.Add(1)
			_, _ = w.Write([]byte("<html>not a tarball</html>"))
		}))
		defer srv.Close()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var buf bytes.Buffer
		var mu sync.Mutex
		logger := log.NewLogger(lockedWriter{mu: &mu, buf: &buf})
		cfg := &Config{
			Home:                    t.TempDir(),
			Name:                    "autod",
			AllowDownloadBinaries:   true,
			UpgradeBinRetryInterval: 10 * time.Millisecond,
		}
		p := upgradetypes.Plan{
			Name: "v1",
			Info: fmt.Sprintf(`{"binaries":{"%s":"%s/release.tar.gz"}}`, OSArch(), srv.URL),
		}

		done := make(chan error, 1)
		go func() {
			done <- waitForUpgradeBinary(ctx, logger, cfg, p)
		}()

		require.Eventually(t, func() bool {
			return gets.Load() >= 4
		}, 5*time.Second, 5*time.Millisecond)
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)

		mu.Lock()
		logged := buf.String()
		mu.Unlock()
		require.Equal(t, 1, strings.Count(logged, warnMsg), "logs:\n%s", logged)
	})

	t.Run("remote info URL checksum mismatch logs one WARN", func(t *testing.T) {
		var gets atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gets.Add(1)
			_, _ = w.Write([]byte(`{"binaries":{"any":"https://example.com/autod"}}`))
		}))
		defer srv.Close()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var buf bytes.Buffer
		var mu sync.Mutex
		logger := log.NewLogger(lockedWriter{mu: &mu, buf: &buf})
		cfg := &Config{
			Home:                     t.TempDir(),
			Name:                     "autod",
			AllowDownloadBinaries:    true,
			DownloadMustHaveChecksum: true,
			UpgradeBinRetryInterval:  10 * time.Millisecond,
		}
		p := upgradetypes.Plan{
			Name: "v1",
			Info: srv.URL + "/info.json?checksum=sha256:0000000000000000000000000000000000000000000000000000000000000000",
		}

		done := make(chan error, 1)
		go func() {
			done <- waitForUpgradeBinary(ctx, logger, cfg, p)
		}()

		require.Eventually(t, func() bool {
			return gets.Load() >= 4
		}, 5*time.Second, 5*time.Millisecond)
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)

		mu.Lock()
		logged := buf.String()
		mu.Unlock()
		require.Equal(t, 1, strings.Count(logged, warnMsg), "logs:\n%s", logged)
	})
}

type lockedWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}
