package main

import (
	"context"
	"fmt"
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

	require.NoError(t, prepareUpgrade(context.Background(), log.NewNopLogger(), cfg, upgradePlan(filepath.Join(testdataRepo, "raw_binary", "missing"))))
}
