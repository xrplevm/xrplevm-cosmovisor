package cosmovisor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	dbm "github.com/cometbft/cometbft-db"
	cmtcfg "github.com/cometbft/cometbft/config"
	cmtstore "github.com/cometbft/cometbft/proto/tendermint/store"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

type blockStoreEnv struct {
	dir, backend string
	err          error
}

// The SDK derives its environment prefix from os.Executable(), not argv[0].
// Resolve the link when the daemon starts, before an operator can replace it.
func daemonBlockStoreEnv(cmd *exec.Cmd) blockStoreEnv {
	path := cmd.Path
	if !filepath.IsAbs(path) {
		path = filepath.Join(cmd.Dir, path)
	}
	exe, err := filepath.EvalSymlinks(path)
	if err != nil {
		return blockStoreEnv{err: fmt.Errorf("resolve daemon executable: %w", err)}
	}
	prefix := strings.NewReplacer("-", "_", ".", "_").Replace(strings.ToUpper(filepath.Base(exe)))
	get := func(key string) string {
		key = prefix + "_" + key
		if cmd.Env == nil {
			return os.Getenv(key)
		}
		key += "="
		for i := len(cmd.Env) - 1; i >= 0; i-- {
			if value, ok := strings.CutPrefix(cmd.Env[i], key); ok {
				return value
			}
		}
		return ""
	}
	return blockStoreEnv{dir: get("DB_DIR"), backend: get("DB_BACKEND")}
}

func (fw *fileWatcher) offlineHeight(ctx context.Context) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	if fw.dbEnv.err != nil {
		return 0, fw.dbEnv.err
	}
	// Running the daemon's config command can create missing configuration files.
	cfg := cmtcfg.DefaultBaseConfig()
	cfg.RootDir = fw.daemonHome
	v := viper.New()
	v.SetConfigFile(filepath.Join(cfg.RootDir, cmtcfg.DefaultConfigDir, cmtcfg.DefaultConfigFileName))
	if err := v.ReadInConfig(); err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, fmt.Errorf("read CometBFT config %q: %w", v.ConfigFileUsed(), err)
	}
	v.SetDefault("db_backend", cfg.DBBackend)
	v.SetDefault("db_dir", cfg.DBPath)
	if fw.dbEnv.backend != "" {
		v.Set("db_backend", fw.dbEnv.backend)
	}
	if fw.dbEnv.dir != "" {
		v.Set("db_dir", fw.dbEnv.dir)
	}

	flags := pflag.NewFlagSet("", pflag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.ParseErrorsAllowlist.UnknownFlags = true
	flags.SetNormalizeFunc(func(_ *pflag.FlagSet, name string) pflag.NormalizedName {
		return pflag.NormalizedName(strings.ReplaceAll(name, "-", "_"))
	})
	flags.StringVar(&cfg.DBBackend, "db_backend", v.GetString("db_backend"), "")
	flags.StringVar(&cfg.DBPath, "db_dir", v.GetString("db_dir"), "")
	if err := flags.Parse(fw.appArgs); err != nil {
		return 0, fmt.Errorf("parse CometBFT database flags: %w", err)
	}

	dir := cfg.DBDir()
	height, err := blockStoreHeight(ctx, dir, dbm.BackendType(cfg.DBBackend))
	if err != nil {
		return 0, fmt.Errorf("read CometBFT blockstore %q (db_backend %q): %w", filepath.Join(dir, "blockstore.db"), cfg.DBBackend, err)
	}
	return height, nil
}

func blockStoreHeight(ctx context.Context, dir string, backend dbm.BackendType) (int64, error) {
	var (
		db  dbm.DB
		err error
	)
	switch backend {
	case dbm.GoLevelDBBackend:
		// GoLevelDB creates a missing LOCK even in read-only mode.
		if _, err := os.Stat(filepath.Join(dir, "blockstore.db", "LOCK")); err != nil {
			return 0, err
		}
		db, err = dbm.NewGoLevelDBWithOpts("blockstore", dir, &opt.Options{ReadOnly: true, ErrorIfMissing: true})
		// GoLevelDB cannot read two journals in read-only mode. A daemon crash during
		// a flush leaves them, and a normal open recovers them.
		if errors.Is(err, io.EOF) {
			db, err = dbm.NewGoLevelDBWithOpts("blockstore", dir, &opt.Options{ErrorIfMissing: true})
		}
	case dbm.PebbleDBBackend:
		db, err = dbm.NewPebbleDBWithOpts("blockstore", dir, &pebble.Options{
			ReadOnly:         true,
			ErrorIfNotExists: true,
			FS:               readOnlyPebbleFS{vfs.Default},
		})
	default:
		return 0, errors.New("unsupported db_backend for offline height lookup")
	}
	if err != nil {
		return 0, err
	}
	defer db.Close()
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	// CometBFT's LoadBlockStoreState panics on read and decoding errors.
	data, err := db.Get([]byte("blockStore"))
	if err != nil {
		return 0, err
	}
	if len(data) == 0 {
		return 0, errors.New("missing blockStore state")
	}
	var state cmtstore.BlockStoreState
	if err := state.Unmarshal(data); err != nil {
		return 0, fmt.Errorf("decode blockStore state: %w", err)
	}
	return state.Height, nil
}

// Pebble's default lock uses os.Create, which truncates LOCK even for read-only opens.
type readOnlyPebbleFS struct{ vfs.FS }

func (readOnlyPebbleFS) Lock(name string) (io.Closer, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	lock := syscall.Flock_t{Type: syscall.F_RDLCK, Whence: io.SeekStart}
	if err := syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lock); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}
