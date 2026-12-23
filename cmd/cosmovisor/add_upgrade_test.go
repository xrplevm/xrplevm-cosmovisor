package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"

	"github.com/xrplevm/xrplevm-cosmovisor"
)

func TestAddUpgradeReinstallManualPlan(t *testing.T) {
	for _, mode := range []os.FileMode{0o600, 0o644, 0o755} {
		t.Run(mode.String(), func(t *testing.T) {
			cfg := &cosmovisor.Config{Home: t.TempDir(), Name: "autod"}
			path := cfg.UpgradeInfoFilePath()
			require.NoError(t, os.Mkdir(filepath.Dir(path), 0o755))
			require.NoError(t, addUpgrade(cfg, false, 100, "amazonas", rawBinary, path))
			require.NoError(t, os.Chmod(path, mode))
			original, err := os.ReadFile(path)
			require.NoError(t, err)

			replacement := filepath.Join(testdataRepo, "chain3-zip_dir", "bin", "autod")
			require.NoError(t, addUpgrade(cfg, true, 100, "amazonas", replacement, path))
			want, err := os.ReadFile(replacement)
			require.NoError(t, err)
			got, err := os.ReadFile(cfg.UpgradeBin("amazonas"))
			require.NoError(t, err)
			require.Equal(t, want, got)
			got, err = os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, original, got)
			info, err := os.Stat(path)
			require.NoError(t, err)
			require.Equal(t, mode, info.Mode().Perm())

			require.NoError(t, addUpgrade(cfg, true, 101, "amazonas", replacement, path))
			info, err = os.Stat(path)
			require.NoError(t, err)
			require.Equal(t, os.FileMode(0o644), info.Mode().Perm())
		})
	}
}

func TestAddUpgradeManualPlan(t *testing.T) {
	cfg := &cosmovisor.Config{Home: t.TempDir(), Name: "autod"}
	path := cfg.UpgradeInfoFilePath()
	require.NoError(t, os.Mkdir(filepath.Dir(path), 0o755))
	for i, height := range []int64{110, 100} {
		require.NoError(t, addUpgrade(cfg, i != 0, height, "amazonas", rawBinary, path))
		info, err := os.Stat(path)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o644), info.Mode().Perm())
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		var plan upgradetypes.Plan
		require.NoError(t, json.Unmarshal(data, &plan))
		require.Equal(t, upgradetypes.Plan{Name: "amazonas", Height: height}, plan)
	}

	require.ErrorContains(t, addUpgrade(cfg, false, 120, "other", rawBinary, path), "file already exists")
	require.NoError(t, processUpgradeList(cfg, [][]string{{"future", rawBinary, "130"}}))
	// The service user reads the batch file, and the backup copies both files.
	for _, file := range []string{path + ".future", cfg.UpgradeInfoBatchFilePath()} {
		info, err := os.Stat(file)
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o644), info.Mode().Perm())
	}
}
