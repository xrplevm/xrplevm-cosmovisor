//go:build darwin || linux

package cosmovisor_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otiai10/copy"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"cosmossdk.io/log/v2"

	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"

	"github.com/xrplevm/xrplevm-cosmovisor"
)

type upgradeTestSuite struct {
	suite.Suite
}

func TestUpgradeTestSuite(t *testing.T) {
	suite.Run(t, new(upgradeTestSuite))
}

func (s *upgradeTestSuite) TestCurrentBin() {
	cfg := prepareConfig(
		s.T(),
		fmt.Sprintf("%s/%s", workDir, "testdata/validate"),
		cosmovisor.Config{
			Name: "dummyd",
		},
	)

	currentBin, err := cfg.CurrentBin()
	s.Require().NoError(err)

	rPath, err := filepath.EvalSymlinks(cfg.GenesisBin())
	s.Require().NoError(err)

	s.Require().Equal(rPath, currentBin)

	// ensure we cannot set this to an invalid value
	for _, name := range []string{"missing", "nobin"} {
		s.Require().Error(cfg.SetCurrentUpgrade(upgradetypes.Plan{Name: name}), name)

		currentBin, err := cfg.CurrentBin()
		s.Require().NoError(err)

		rPath, err := filepath.EvalSymlinks(cfg.GenesisBin())
		s.Require().NoError(err)

		s.Require().Equal(rPath, currentBin, name)
	}

	// try a few times to make sure this can be reproduced
	for _, name := range []string{"chain2", "chain3", "chain2"} {
		// now set it to a valid upgrade and make sure CurrentBin is now set properly
		err = cfg.SetCurrentUpgrade(upgradetypes.Plan{Name: name})
		s.Require().NoError(err)
		// we should see current point to the new upgrade dir
		currentBin, err := cfg.CurrentBin()
		s.Require().NoError(err)

		rPath, err := filepath.EvalSymlinks(cfg.UpgradeBin(name))
		s.Require().NoError(err)

		s.Require().Equal(rPath, currentBin)
	}
}

func (s *upgradeTestSuite) TestCurrentAlwaysSymlinkToDirectory() {
	cfg := prepareConfig(
		s.T(),
		fmt.Sprintf("%s/%s", workDir, "testdata/validate"),
		cosmovisor.Config{
			Name: "dummyd",
		},
	)

	currentBin, err := cfg.CurrentBin()
	s.Require().NoError(err)

	rPath, err := filepath.EvalSymlinks(cfg.GenesisBin())
	s.Require().NoError(err)

	s.Require().Equal(rPath, currentBin)
	s.assertCurrentLink(cfg, "genesis")

	err = cfg.SetCurrentUpgrade(upgradetypes.Plan{Name: "chain2"})
	s.Require().NoError(err)
	currentBin, err = cfg.CurrentBin()
	s.Require().NoError(err)

	eval, err := filepath.EvalSymlinks(cfg.UpgradeBin("chain2"))
	s.Require().NoError(err)

	s.Require().Equal(eval, currentBin)
	s.assertCurrentLink(cfg, filepath.Join("upgrades", "chain2"))
}

func (s *upgradeTestSuite) TestSetCurrentUpgradeLeavesLinkUnchangedOnInfoWriteError() {
	cfg := prepareConfig(
		s.T(),
		fmt.Sprintf("%s/%s", workDir, "testdata/validate"),
		cosmovisor.Config{Name: "dummyd"},
	)

	s.Require().NoError(os.Mkdir(filepath.Join(cfg.UpgradeDir("chain2"), upgradetypes.UpgradeInfoFilename), 0o755))

	err := cfg.SetCurrentUpgrade(upgradetypes.Plan{Name: "chain2", Height: 49})
	s.Require().Error(err)
	requireCurrentBin(s.T(), cfg, cfg.GenesisBin())
	s.assertCurrentLink(cfg, "genesis")
}

func (s *upgradeTestSuite) TestCurrentBinFailsOnBrokenOrNonSymlinkCurrent() {
	cfg := prepareConfig(
		s.T(),
		fmt.Sprintf("%s/%s", workDir, "testdata/validate"),
		cosmovisor.Config{Name: "dummyd"},
	)

	curLink := filepath.Join(cfg.Root(), "current")
	s.Require().NoError(os.Symlink("upgrades/does-not-exist", curLink))

	_, err := cfg.CurrentBin()
	s.Require().Error(err)
	s.assertCurrentLink(cfg, "upgrades/does-not-exist")

	// SetCurrentUpgrade still atomically replaces a dangling symlink with a validated upgrade.
	s.Require().NoError(cfg.SetCurrentUpgrade(upgradetypes.Plan{Name: "chain2", Height: 49}))
	requireCurrentBin(s.T(), cfg, cfg.UpgradeBin("chain2"))
	s.assertCurrentLink(cfg, filepath.Join("upgrades", "chain2"))

	// A non-symlink at current must also fail without being overwritten.
	s.Require().NoError(os.Remove(curLink))
	s.Require().NoError(os.WriteFile(curLink, []byte("not a link"), 0o600))
	_, err = cfg.CurrentBin()
	s.Require().Error(err)
	info, statErr := os.Lstat(curLink)
	s.Require().NoError(statErr)
	s.Require().True(info.Mode().IsRegular())
}

func (s *upgradeTestSuite) assertCurrentLink(cfg *cosmovisor.Config, target string) {
	link := filepath.Join(cfg.Root(), "current")

	// ensure this is a symlink
	info, err := os.Lstat(link)
	s.Require().NoError(err)
	s.Require().Equal(os.ModeSymlink, info.Mode()&os.ModeSymlink)

	dest, err := os.Readlink(link)
	s.Require().NoError(err)
	s.Require().Equal(target, dest)
}

// TODO: test with download (and test all download functions)
func (s *upgradeTestSuite) TestUpgradeBinaryNoDownloadUrl() {
	cfg := prepareConfig(
		s.T(),
		fmt.Sprintf("%s/%s", workDir, "testdata/validate"),
		cosmovisor.Config{
			Name:                  "dummyd",
			AllowDownloadBinaries: true,
		},
	)

	logger := log.NewLogger(os.Stdout).With(log.ModuleKey, "cosmovisor")

	currentBin, err := cfg.CurrentBin()
	s.Require().NoError(err)

	rPath, err := filepath.EvalSymlinks(cfg.GenesisBin())
	s.Require().NoError(err)

	s.Require().Equal(rPath, currentBin)

	// do upgrade ignores bad files
	for _, name := range []string{"missing", "nobin"} {
		info := upgradetypes.Plan{Name: name}
		err = cosmovisor.UpgradeBinary(logger, cfg, info)
		s.Require().Error(err, name)
		currentBin, err := cfg.CurrentBin()
		s.Require().NoError(err)

		rPath, err := filepath.EvalSymlinks(cfg.GenesisBin())
		s.Require().NoError(err)

		s.Require().Equal(rPath, currentBin, name)
	}

	// make sure it updates a few times
	for _, upgrade := range []string{"chain2", "chain3"} {
		// now set it to a valid upgrade and make sure CurrentBin is now set properly
		info := upgradetypes.Plan{Name: upgrade}
		err = cosmovisor.UpgradeBinary(logger, cfg, info)
		s.Require().NoError(err)
		// we should see current point to the new upgrade dir
		upgradeBin := cfg.UpgradeBin(upgrade)
		currentBin, err := cfg.CurrentBin()
		s.Require().NoError(err)

		rPath, err := filepath.EvalSymlinks(upgradeBin)
		s.Require().NoError(err)

		s.Require().Equal(rPath, currentBin)
	}
}

func (s *upgradeTestSuite) TestUpgradeBinary() {
	logger := log.NewLogger(os.Stdout).With(log.ModuleKey, "cosmovisor")

	emptyFile := filepath.Join(s.T().TempDir(), "autod")
	s.Require().NoError(os.WriteFile(emptyFile, nil, 0o600))

	rawBinBytes, err := os.ReadFile(filepath.Join(workDir, "testdata/repo/raw_binary/autod"))
	s.Require().NoError(err)
	var gzBuf bytes.Buffer
	gzw := gzip.NewWriter(&gzBuf)
	_, err = gzw.Write(rawBinBytes)
	s.Require().NoError(err)
	s.Require().NoError(gzw.Close())
	gzFile := filepath.Join(s.T().TempDir(), "autod.gz")
	s.Require().NoError(os.WriteFile(gzFile, gzBuf.Bytes(), 0o600))

	cases := map[string]struct {
		url              string
		mustHaveChecksum bool
		canDownload      bool
		validBinary      bool
		installedBinary  string
		expectedErr      string
	}{
		"get raw binary with checksum": {
			// sha256sum ./testdata/repo/raw_binary/autod
			url:             workDir + "/testdata/repo/raw_binary/autod?checksum=sha256:e6bc7851600a2a9917f7bf88eb7bdee1ec162c671101485690b4deb089077b0d",
			canDownload:     true,
			validBinary:     true,
			installedBinary: workDir + "/testdata/repo/raw_binary/autod",
		},
		"get raw binary without checksum": {
			url:             workDir + "/testdata/repo/raw_binary/autod",
			canDownload:     true,
			validBinary:     true,
			installedBinary: workDir + "/testdata/repo/raw_binary/autod",
		},
		"get raw binary with required checksum": {
			url:              workDir + "/testdata/repo/raw_binary/autod?checksum=sha256:e6bc7851600a2a9917f7bf88eb7bdee1ec162c671101485690b4deb089077b0d",
			mustHaveChecksum: true,
			canDownload:      true,
			validBinary:      true,
			installedBinary:  workDir + "/testdata/repo/raw_binary/autod",
		},
		"get raw binary without required checksum": {
			url:              workDir + "/testdata/repo/raw_binary/autod",
			mustHaveChecksum: true,
			canDownload:      false,
			expectedErr:      "missing checksum query parameter",
		},
		"reject scp-style git url": {
			url:         "git@github.com:org/repo.git",
			canDownload: false,
			expectedErr: "invalid binary url",
		},
		"get raw binary with invalid checksum": {
			url:         workDir + "/testdata/repo/raw_binary/autod?checksum=sha256:73e2bd6cbb99261733caf137015d5cc58e3f96248d8b01da68be8564989dd906",
			canDownload: false,
		},
		"get zipped directory with valid checksum": {
			url:             workDir + "/testdata/repo/chain3-zip_dir/autod.zip?checksum=sha256:8951f52a0aea8617de0ae459a20daf704c29d259c425e60d520e363df0f166b4",
			canDownload:     true,
			validBinary:     true,
			installedBinary: workDir + "/testdata/repo/chain3-zip_dir/bin/autod",
		},
		"get zipped root binary with valid checksum": {
			url:             workDir + "/testdata/repo/chain2-zip_bin/autod.zip?checksum=sha256:e84db844e123e3bb888c9ec52f6768ae29fbef7c17eaf8fc7431485a65dae6b9",
			canDownload:     true,
			validBinary:     true,
			installedBinary: workDir + "/testdata/repo/chain2-zip_bin/autod",
		},
		"get zipped directory with invalid checksum": {
			url:         workDir + "/testdata/repo/chain3-zip_dir/autod.zip?checksum=sha256:73e2bd6cbb99261733caf137015d5cc58e3f96248d8b01da68be8564989dd906",
			canDownload: false,
		},
		"invalid url": {
			url:         workDir + "/testdata/repo/bad_dir/autod?checksum=sha256:73e2bd6cbb99261733caf137015d5cc58e3f96248d8b01da68be8564989dd906",
			canDownload: false,
		},
		"get gzipped binary without world-writable permissions": {
			url:             gzFile,
			canDownload:     true,
			validBinary:     true,
			installedBinary: workDir + "/testdata/repo/raw_binary/autod",
		},
		"get empty file with valid checksum": {
			url:         emptyFile + "?checksum=sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
			canDownload: false,
		},
		"valid remote": {
			url:             "https://github.com/cosmos/cosmos-sdk/raw/main/tools/cosmovisor/testdata/repo/chain3-zip_dir/autod.zip?checksum=sha256:8951f52a0aea8617de0ae459a20daf704c29d259c425e60d520e363df0f166b4",
			canDownload:     true,
			validBinary:     true,
			installedBinary: workDir + "/testdata/repo/chain3-zip_dir/bin/autod",
		},
	}

	for label, tc := range cases {
		s.Run(label, func() {
			var err error
			cfg := prepareConfig(
				s.T(),
				fmt.Sprintf("%s/%s", workDir, "testdata/download"),
				cosmovisor.Config{
					Name:                     "autod",
					AllowDownloadBinaries:    true,
					DownloadMustHaveChecksum: tc.mustHaveChecksum,
				},
			)

			url := tc.url
			if strings.HasPrefix(url, "./") {
				url, err = filepath.Abs(url)
				s.Require().NoError(err)
			}

			plan := upgradetypes.Plan{
				Name: "amazonas",
				Info: fmt.Sprintf(`{"binaries":{"%s": "%s"}}`, cosmovisor.OSArch(), url),
			}

			err = cosmovisor.UpgradeBinary(logger, cfg, plan)
			if !tc.canDownload {
				s.Require().ErrorContains(err, tc.expectedErr)
				s.Require().Empty(s.upgradeDirNames(cfg))
				return
			}
			s.Require().NoError(err)
			s.Require().Equal([]string{plan.Name}, s.upgradeDirNames(cfg))

			upgradeDir, err := os.Stat(cfg.UpgradeDir(plan.Name))
			s.Require().NoError(err)
			s.Require().Equal(os.FileMode(0o755), upgradeDir.Mode().Perm())

			binInfo, err := os.Lstat(cfg.UpgradeBin(plan.Name))
			s.Require().NoError(err)
			s.Require().True(binInfo.Mode().IsRegular(), "installed binary must be a regular file, got mode %v", binInfo.Mode())
			s.Require().Zero(binInfo.Mode().Perm() & 0o022)

			expected, err := os.ReadFile(tc.installedBinary)
			s.Require().NoError(err)
			installed, err := os.ReadFile(cfg.UpgradeBin(plan.Name))
			s.Require().NoError(err)
			s.Require().Equal(expected, installed)

			s.assertCurrentLink(cfg, filepath.Join("upgrades", plan.Name))
		})
	}
}

func (s *upgradeTestSuite) upgradeDirNames(cfg *cosmovisor.Config) []string {
	entries, err := os.ReadDir(cfg.BaseUpgradeDir())
	if os.IsNotExist(err) {
		return nil
	}
	s.Require().NoError(err)

	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func (s *upgradeTestSuite) TestUpgradeBinarySinglePassTarGzAndReal404() {
	logger := log.NewTestLogger(s.T())

	binaryContent := []byte("#!/bin/sh\necho ok\n")
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	s.Require().NoError(tw.WriteHeader(&tar.Header{Name: "bin/", Typeflag: tar.TypeDir, Mode: 0o755}))
	s.Require().NoError(tw.WriteHeader(&tar.Header{Name: "bin/autod", Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(binaryContent))}))
	_, err := tw.Write(binaryContent)
	s.Require().NoError(err)
	s.Require().NoError(tw.WriteHeader(&tar.Header{Name: "README.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: 2}))
	_, err = tw.Write([]byte("hi"))
	s.Require().NoError(err)
	s.Require().NoError(tw.Close())
	s.Require().NoError(gz.Close())
	archiveBytes := archive.Bytes()
	archiveSum := sha256.Sum256(archiveBytes)

	var tarHits, rawHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/node_v1.tar.gz":
			tarHits.Add(1)
			_, _ = w.Write(archiveBytes)
		case "/raw_missing":
			rawHits.Add(1)
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := prepareConfig(s.T(), fmt.Sprintf("%s/%s", workDir, "testdata/download"), cosmovisor.Config{
		Name:                     "autod",
		AllowDownloadBinaries:    true,
		DownloadMustHaveChecksum: true,
	})
	tarPlan := upgradetypes.Plan{
		Name: "v1",
		Info: fmt.Sprintf(`{"binaries":{"%s":"%s/node_v1.tar.gz?checksum=sha256:%s"}}`,
			cosmovisor.OSArch(), srv.URL, hex.EncodeToString(archiveSum[:])),
	}
	s.Require().NoError(cosmovisor.UpgradeBinary(logger, cfg, tarPlan))
	s.Require().Equal(int32(1), tarHits.Load(), "tar.gz archive must be downloaded once")

	cfg2 := prepareConfig(s.T(), fmt.Sprintf("%s/%s", workDir, "testdata/download"), cosmovisor.Config{
		Name:                     "autod",
		AllowDownloadBinaries:    true,
		DownloadMustHaveChecksum: true,
	})
	rawPlan := upgradetypes.Plan{
		Name: "v2",
		Info: fmt.Sprintf(`{"binaries":{"%s":"%s/raw_missing?checksum=sha256:%s"}}`,
			cosmovisor.OSArch(), srv.URL, hex.EncodeToString(archiveSum[:])),
	}
	err = cosmovisor.UpgradeBinary(logger, cfg2, rawPlan)
	s.Require().ErrorContains(err, "404")
	s.Require().NotContains(err.Error(), "directory download")
	s.Require().Equal(int32(1), rawHits.Load(), "404 check must send a single GET request")
	s.Require().Empty(s.upgradeDirNames(cfg2))
}

func (s *upgradeTestSuite) TestUpgradeBinaryEmptyFileOnDisk() {
	logger := log.NewLogger(os.Stdout).With(log.ModuleKey, "cosmovisor")
	cfg := prepareConfig(
		s.T(),
		fmt.Sprintf("%s/%s", workDir, "testdata/download"),
		cosmovisor.Config{
			Name:                  "autod",
			AllowDownloadBinaries: true,
		},
	)

	plan := upgradetypes.Plan{
		Name: "amazonas",
		Info: fmt.Sprintf(`{"binaries":{"%s": "%s"}}`, cosmovisor.OSArch(), workDir+"/testdata/repo/raw_binary/autod?checksum=sha256:e6bc7851600a2a9917f7bf88eb7bdee1ec162c671101485690b4deb089077b0d"),
	}
	upgradeBin := cfg.UpgradeBin(plan.Name)
	s.Require().NoError(os.MkdirAll(filepath.Dir(upgradeBin), 0o755))
	s.Require().NoError(os.WriteFile(upgradeBin, nil, 0o600))

	err := cosmovisor.UpgradeBinary(logger, cfg, plan)
	s.Require().ErrorContains(err, "upgrade dir already exists, won't overwrite")

	info, err := os.Stat(upgradeBin)
	s.Require().NoError(err)
	s.Require().Zero(info.Size())
	s.Require().Equal(os.FileMode(0o600), info.Mode().Perm())

	requireCurrentBin(s.T(), cfg, cfg.GenesisBin())
}

func (s *upgradeTestSuite) TestUpgradeBinaryDanglingUpgradeDirSymlink() {
	logger := log.NewLogger(os.Stdout).With(log.ModuleKey, "cosmovisor")
	cfg := prepareConfig(
		s.T(),
		fmt.Sprintf("%s/%s", workDir, "testdata/download"),
		cosmovisor.Config{
			Name:                  "autod",
			AllowDownloadBinaries: true,
		},
	)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("#!/bin/sh\necho ok\n"))
	}))
	defer srv.Close()

	plan := upgradetypes.Plan{
		Name: "amazonas",
		Info: fmt.Sprintf(`{"binaries":{"%s": "%s/autod"}}`, cosmovisor.OSArch(), srv.URL),
	}
	s.Require().NoError(os.MkdirAll(cfg.BaseUpgradeDir(), 0o755))
	s.Require().NoError(os.Symlink(filepath.Join(s.T().TempDir(), "missing"), cfg.UpgradeDir(plan.Name)))

	err := cosmovisor.UpgradeBinary(logger, cfg, plan)
	s.Require().ErrorContains(err, "upgrade dir already exists, won't overwrite")
	s.Require().Zero(hits.Load())
}

func (s *upgradeTestSuite) TestUpgradeBinaryClearsStaleAndReadOnlyStagingDir() {
	logger := log.NewLogger(os.Stdout).With(log.ModuleKey, "cosmovisor")
	cfg := prepareConfig(
		s.T(),
		fmt.Sprintf("%s/%s", workDir, "testdata/download"),
		cosmovisor.Config{
			Name:                  "autod",
			AllowDownloadBinaries: true,
		},
	)

	var archive bytes.Buffer
	gzipWriter := gzip.NewWriter(&archive)
	tarWriter := tar.NewWriter(gzipWriter)
	binary := []byte("#!/bin/sh\n")
	s.Require().NoError(tarWriter.WriteHeader(&tar.Header{Name: "release/", Typeflag: tar.TypeDir, Mode: 0o555}))
	s.Require().NoError(tarWriter.WriteHeader(&tar.Header{Name: "release/other", Typeflag: tar.TypeReg, Mode: 0o555, Size: int64(len(binary))}))
	_, err := tarWriter.Write(binary)
	s.Require().NoError(err)
	s.Require().NoError(tarWriter.Close())
	s.Require().NoError(gzipWriter.Close())
	archiveFile := filepath.Join(s.T().TempDir(), "autod.tar.gz")
	s.Require().NoError(os.WriteFile(archiveFile, archive.Bytes(), 0o600))

	plan := upgradetypes.Plan{
		Name: "amazonas",
		Info: fmt.Sprintf(`{"binaries":{"%s": "%s"}}`, cosmovisor.OSArch(), archiveFile),
	}
	s.Require().Error(cosmovisor.UpgradeBinary(logger, cfg, plan))
	s.Require().Empty(s.upgradeDirNames(cfg))

	expiredDir := filepath.Join(cfg.BaseUpgradeDir(), "%download-expired")
	s.Require().NoError(os.MkdirAll(expiredDir, 0o755))
	s.Require().NoError(os.WriteFile(filepath.Join(expiredDir, "stale"), []byte("stale"), 0o600))
	oldTime := time.Now().Add(-time.Hour)
	s.Require().NoError(os.Chtimes(expiredDir, oldTime, oldTime))

	var roRootArchive bytes.Buffer
	roGz := gzip.NewWriter(&roRootArchive)
	roTar := tar.NewWriter(roGz)
	roBin := []byte("#!/bin/sh\necho ok\n")
	s.Require().NoError(roTar.WriteHeader(&tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o555}))
	s.Require().NoError(roTar.WriteHeader(&tar.Header{Name: "./autod", Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(roBin))}))
	_, err = roTar.Write(roBin)
	s.Require().NoError(err)
	s.Require().NoError(roTar.Close())
	s.Require().NoError(roGz.Close())
	roArchiveFile := filepath.Join(s.T().TempDir(), "ro-root.tar.gz")
	s.Require().NoError(os.WriteFile(roArchiveFile, roRootArchive.Bytes(), 0o600))

	plan.Info = fmt.Sprintf(`{"binaries":{"%s": "%s"}}`, cosmovisor.OSArch(), roArchiveFile)
	s.Require().NoError(cosmovisor.UpgradeBinary(logger, cfg, plan))
	s.Require().Equal([]string{plan.Name}, s.upgradeDirNames(cfg))
	s.Require().NoFileExists(filepath.Join(cfg.UpgradeDir(plan.Name), "stale"))
	installed, err := os.ReadFile(cfg.UpgradeBin(plan.Name))
	s.Require().NoError(err)
	s.Require().Equal(roBin, installed)
}

func (s *upgradeTestSuite) TestUpgradeBinaryRejectsSymlinkedBinDir() {
	if _, err := exec.LookPath("git"); err != nil {
		s.T().Skip("git not available")
	}

	logger := log.NewTestLogger(s.T())
	cfg := prepareConfig(
		s.T(),
		fmt.Sprintf("%s/%s", workDir, "testdata/download"),
		cosmovisor.Config{
			Name:                  "autod",
			AllowDownloadBinaries: true,
		},
	)

	externalDir := s.T().TempDir()
	s.Require().NoError(os.Chmod(externalDir, 0o700))

	repoDir := s.T().TempDir()
	runGit := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = repoDir
		out, err := cmd.CombinedOutput()
		s.Require().NoError(err, "git %v failed: %s", args, out)
	}
	runGit("init")
	s.Require().NoError(os.Symlink(externalDir, filepath.Join(repoDir, "bin")))
	rootBin := filepath.Join(repoDir, "autod")
	s.Require().NoError(os.WriteFile(rootBin, []byte("#!/bin/sh\necho ok\n"), 0o600))
	s.Require().NoError(os.Chmod(rootBin, 0o755))
	runGit("add", "bin", "autod")
	runGit("-c", "user.name=test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-m", "init")

	plan := upgradetypes.Plan{
		Name: "amazonas",
		Info: fmt.Sprintf(`{"binaries":{"%s": "git::file://%s"}}`, cosmovisor.OSArch(), repoDir),
	}
	err := cosmovisor.UpgradeBinary(logger, cfg, plan)
	s.Require().ErrorContains(err, "is not a directory")
	s.Require().Empty(s.upgradeDirNames(cfg))
	s.Require().NoFileExists(filepath.Join(externalDir, "autod"))

	info, err := os.Stat(externalDir)
	s.Require().NoError(err)
	s.Require().Equal(os.FileMode(0o700), info.Mode().Perm())
}

func (s *upgradeTestSuite) TestOsArch() {
	// all download tests will fail if we are not on linux or darwin...
	hosts := []string{
		"linux/arm64",
		"linux/amd64",
		"darwin/amd64",
		"darwin/arm64",
	}

	s.Require().True(slices.Contains(hosts, cosmovisor.OSArch()))
}

// copyTestData will make a tempdir and then
// "cp -r" a subdirectory under testdata there
// returns the directory (which can now be used as Config.Home) and modified safely
func copyTestData(t *testing.T, testData string) string {
	t.Helper()
	tmpdir := t.TempDir()
	require.NoError(t, copy.Copy(testData, tmpdir))

	return tmpdir
}

func requireCurrentBin(t *testing.T, cfg *cosmovisor.Config, expectedBin string) {
	t.Helper()
	currentBin, err := cfg.CurrentBin()
	require.NoError(t, err)
	rPath, err := filepath.EvalSymlinks(expectedBin)
	require.NoError(t, err)
	require.Equal(t, rPath, currentBin)
}

func prepareConfig(t *testing.T, testData string, config cosmovisor.Config) *cosmovisor.Config {
	t.Helper()

	tmpdir := copyTestData(t, testData)

	config.Home = tmpdir

	t.Chdir(config.Root())

	return &config
}
