package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"cosmossdk.io/log/v2"

	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"

	"github.com/xrplevm/xrplevm-cosmovisor"
)

var testdataRepo = func() string {
	dir, err := filepath.Abs("../../testdata/repo")
	if err != nil {
		panic(err)
	}
	return dir
}()

var rawBinary = filepath.Join(testdataRepo, "raw_binary", "autod")

const rawBinaryChecksum = "sha256:e6bc7851600a2a9917f7bf88eb7bdee1ec162c671101485690b4deb089077b0d"

func upgradePlan(binaryURL string) upgradetypes.Plan {
	return upgradetypes.Plan{
		Name:   "amazonas",
		Height: 100,
		Info:   fmt.Sprintf(`{"binaries":{"%s": "%s"}}`, cosmovisor.OSArch(), binaryURL),
	}
}

func TestPrepareUpgrade(t *testing.T) {
	cfg := &cosmovisor.Config{Home: t.TempDir(), Name: "autod", DownloadMustHaveChecksum: true}

	err := prepareUpgrade(context.Background(), log.NewNopLogger(), cfg, upgradePlan(rawBinary))
	require.ErrorContains(t, err, "missing checksum query parameter")
	require.NoDirExists(t, cfg.UpgradeDir("amazonas"))

	require.NoError(t, prepareUpgrade(context.Background(), log.NewNopLogger(), cfg, upgradePlan(rawBinary+"?checksum="+rawBinaryChecksum)))
	expected, err := os.ReadFile(rawBinary)
	require.NoError(t, err)
	installed, err := os.ReadFile(cfg.UpgradeBin("amazonas"))
	require.NoError(t, err)
	require.Equal(t, expected, installed)
	require.NoFileExists(t, filepath.Join(cfg.UpgradeDir("amazonas"), upgradetypes.UpgradeInfoFilename))

	missing := filepath.Join(testdataRepo, "raw_binary", "missing") + "?checksum=" + rawBinaryChecksum
	err = prepareUpgrade(context.Background(), log.NewNopLogger(), cfg, upgradePlan(missing))
	require.ErrorContains(t, err, "cannot download binary")
}

func TestPrepareUpgradeSameName(t *testing.T) {
	raw := rawBinary + "?checksum=" + rawBinaryChecksum
	archive := filepath.Join(testdataRepo, "chain3-zip_dir", "autod.zip") + "?checksum=sha256:8951f52a0aea8617de0ae459a20daf704c29d259c425e60d520e363df0f166b4"
	cases := map[string]struct {
		first, replacement string
	}{
		"raw replacement":     {archive, raw},
		"archive replacement": {raw, archive},
	}

	for label, tc := range cases {
		t.Run(label, func(t *testing.T) {
			cfg := &cosmovisor.Config{Home: t.TempDir(), Name: "autod", DownloadMustHaveChecksum: true}
			logger := log.NewNopLogger()
			first := upgradePlan(tc.first)
			require.NoError(t, prepareUpgrade(t.Context(), logger, cfg, first))
			bin := cfg.UpgradeBin(first.Name)
			before, err := os.Stat(bin)
			require.NoError(t, err)
			original, err := os.ReadFile(bin)
			require.NoError(t, err)

			require.NoError(t, os.Chmod(bin, 0o600))
			require.NoError(t, prepareUpgrade(t.Context(), logger, cfg, first))
			next := upgradePlan(tc.replacement)
			next.Height++
			err = prepareUpgrade(t.Context(), logger, cfg, next)
			require.ErrorContains(t, err, "add-upgrade --force")

			after, err := os.Stat(bin)
			require.NoError(t, err)
			require.True(t, os.SameFile(before, after))
			require.NotZero(t, after.Mode().Perm()&0o100)
			installed, err := os.ReadFile(bin)
			require.NoError(t, err)
			require.Equal(t, original, installed)
			entries, err := os.ReadDir(cfg.BaseUpgradeDir())
			require.NoError(t, err)
			require.Len(t, entries, 1)
		})
	}
}

func TestPrepareUpgradeLegacyBinary(t *testing.T) {
	requested := filepath.Join(t.TempDir(), "autod")
	leftover := bytes.Repeat([]byte("binary"), 10000)
	require.NoError(t, os.WriteFile(requested, leftover, 0o600))
	checked := fmt.Sprintf("%s?checksum=sha256:%x", requested, sha256.Sum256(leftover))
	leftover[len(leftover)-1] ^= 1

	cases := map[string]struct {
		url, wantErr string
	}{
		"different bytes":  {checked, "add-upgrade --force"},
		"missing checksum": {requested, "missing checksum query parameter"},
		"wrong checksum":   {requested + "?checksum=" + rawBinaryChecksum, "Checksums did not match"},
	}

	for label, tc := range cases {
		t.Run(label, func(t *testing.T) {
			cfg := &cosmovisor.Config{Home: t.TempDir(), Name: "autod", DownloadMustHaveChecksum: true}
			plan := upgradePlan(tc.url)
			bin := cfg.UpgradeBin(plan.Name)
			require.NoError(t, os.MkdirAll(filepath.Dir(bin), 0o755))
			require.NoError(t, os.WriteFile(bin, leftover, 0o600))

			err := prepareUpgrade(t.Context(), log.NewNopLogger(), cfg, plan)
			info, statErr := os.Stat(bin)
			require.NoError(t, statErr)
			require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
			require.ErrorContains(t, err, tc.wantErr)
			installed, err := os.ReadFile(bin)
			require.NoError(t, err)
			require.Equal(t, leftover, installed)
		})
	}
}

func TestPrepareUpgradeDuringManualInstall(t *testing.T) {
	cfg := &cosmovisor.Config{Home: t.TempDir(), Name: "autod", AllowDownloadBinaries: true, DownloadMustHaveChecksum: true}
	requested, err := os.ReadFile(rawBinary)
	require.NoError(t, err)
	manual := filepath.Join(testdataRepo, "chain3-zip_dir", "bin", "autod")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if err := addUpgrade(cfg, false, 0, "amazonas", manual, ""); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(requested)
	}))
	defer srv.Close()

	plan := upgradePlan(srv.URL + "/autod?checksum=" + rawBinaryChecksum)
	err = prepareUpgrade(t.Context(), log.NewNopLogger(), cfg, plan)
	require.ErrorContains(t, err, "add-upgrade --force")

	plan.Info = ""
	require.NoError(t, cosmovisor.UpgradeBinary(log.NewNopLogger(), cfg, plan))
	current, err := cfg.CurrentBin()
	require.NoError(t, err)
	installed, err := os.ReadFile(current)
	require.NoError(t, err)
	expected, err := os.ReadFile(manual)
	require.NoError(t, err)
	require.Equal(t, expected, installed)
}

func TestPrepareUpgradeEmptyDir(t *testing.T) {
	cfg := &cosmovisor.Config{Home: t.TempDir(), Name: "autod"}
	plan := upgradePlan(rawBinary)
	dir := cfg.UpgradeDir(plan.Name)
	require.NoError(t, os.MkdirAll(dir, 0o755))

	err := prepareUpgrade(t.Context(), log.NewNopLogger(), cfg, plan)
	require.ErrorContains(t, err, "upgrade dir already exists, won't overwrite")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestPrepareUpgradeRecase(t *testing.T) {
	cases := map[string]struct {
		disableRecase bool
		expectedDir   string
	}{
		"name is changed to lower case": {expectedDir: "amazonas"},
		"recase is disabled":            {disableRecase: true, expectedDir: "Amazonas"},
	}

	for label, tc := range cases {
		t.Run(label, func(t *testing.T) {
			cfg := &cosmovisor.Config{Home: t.TempDir(), Name: "autod", DisableRecase: tc.disableRecase}
			plan := upgradePlan(rawBinary + "?checksum=" + rawBinaryChecksum)
			plan.Name = "Amazonas"

			require.NoError(t, prepareUpgrade(context.Background(), log.NewNopLogger(), cfg, plan))
			require.FileExists(t, cfg.UpgradeBin(tc.expectedDir))
		})
	}
}
