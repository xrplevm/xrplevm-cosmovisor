package cosmovisor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	upgradetypes "github.com/cosmos/cosmos-sdk/x/upgrade/types"
)

const pendingBackupPrefix = ".pending-backup-"

type pendingBackup struct {
	Directory string `json:"directory"`
	Command   []byte `json:"command"`
}

func (l Launcher) backupRecord(plan upgradetypes.Plan) string {
	key := fmt.Appendf(nil, "%q %q %q %d %q", filepath.Clean(l.cfg.Home), l.fw.currentBin, plan.Name, plan.Height, plan.Info)
	return filepath.Join(l.cfg.Root(), fmt.Sprintf("%s%x", pendingBackupPrefix, sha256.Sum256(key)))
}

func (l Launcher) backupCommand() []byte {
	sum := sha256.Sum256(fmt.Appendf(nil, "%q", l.fw.appArgs))
	return sum[:]
}

func (l Launcher) readPendingBackup(plan upgradetypes.Plan) (*pendingBackup, error) {
	path := l.backupRecord(plan)
	bz, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var backup pendingBackup
	if err == nil {
		err = json.Unmarshal(bz, &backup)
	}
	if err == nil && (len(backup.Command) != sha256.Size || !strings.HasPrefix(filepath.Base(backup.Directory), "data-backup-")) {
		err = errors.New("incomplete record")
	}
	if err != nil {
		return nil, fmt.Errorf("cannot read pending backup record %q: %w. Verify the backup and data before moving the record aside and retrying", path, err)
	}
	return &backup, nil
}

// Match the daemon's start command, not a flag value or a positional argument
// such as the key name in "keys show start".
func isStartCommand(args []string) bool {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			return false
		case arg == "", arg == "--trace", arg == "--log_no_color", arg == "--log-no-color":
			continue
		case !strings.HasPrefix(arg, "-"):
			help := i+2 == len(args) && (args[i+1] == "--help" || args[i+1] == "-h")
			return arg == "start" && !help
		case strings.Contains(arg, "="):
			continue
		case strings.HasPrefix(arg, "--") || len(arg) == 2:
			i++ // Skip the separate value of a Cosmos SDK root flag.
		}
	}
	return false
}

// A copied link is reusable only if it resolves within each tree. A link
// in place of data itself leaves no tree to verify.
func unverifiedBackupLink(data, link string) bool {
	if link == data {
		return true
	}
	rel, err := filepath.Rel(data, link)
	if err != nil {
		return true
	}
	root, err := os.OpenRoot(data)
	if err != nil {
		return true
	}
	defer root.Close()
	_, err = root.Stat(rel)
	return err != nil
}

// Check only the top level at startup. The copy visits nested links later.
func firstUnverifiedBackupLink(data string) string {
	info, err := os.Lstat(data)
	if err != nil {
		return ""
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return data
	}
	entries, err := os.ReadDir(data)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		if entry.Type()&fs.ModeSymlink != 0 {
			path := filepath.Join(data, entry.Name())
			if unverifiedBackupLink(data, path) {
				return path
			}
		}
	}
	return ""
}

// Starting the old daemon again can rotate database files or advance a manual
// upgrade past its backup. Only resume the invocation that reached the upgrade.
func (l Launcher) resumePendingUpgrade() (bool, error) {
	if l.cfg.UnsafeSkipBackup {
		return false, nil
	}
	plan, err := parseUpgradeInfoFile(l.cfg.UpgradeInfoFilePath(), l.cfg.DisableRecase)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || !isStartCommand(l.fw.appArgs) {
			return false, nil
		}
		// The record name depends on the plan, so any record can belong to this one.
		records, globErr := fs.Glob(os.DirFS(l.cfg.Root()), pendingBackupPrefix+"*")
		if globErr != nil {
			return false, globErr
		}
		if len(records) == 0 {
			return false, nil
		}
		return false, fmt.Errorf("cannot use upgrade plan %q while pending backup record %q exists: %w. Correct the plan or its permissions before retrying", l.cfg.UpgradeInfoFilePath(), filepath.Join(l.cfg.Root(), records[0]), err)
	}
	if IsSkipUpgradeHeight(l.fw.appArgs, plan) {
		return false, nil
	}
	backup, err := l.readPendingBackup(plan)
	if err != nil || backup == nil {
		return false, err
	}
	if !bytes.Equal(backup.Command, l.backupCommand()) {
		if isStartCommand(l.fw.appArgs) {
			return false, fmt.Errorf("start arguments differ from pending backup record %q. Retry with the original start arguments or follow the README recovery steps before moving the record aside", l.backupRecord(plan))
		}
		return false, nil
	}
	l.fw.currentInfo = plan
	return true, nil
}

func (l Launcher) backupForUpgrade(ctx context.Context) error {
	if l.cfg.UnsafeSkipBackup {
		return nil
	}
	plan, err := parseUpgradeInfoFile(l.cfg.UpgradeInfoFilePath(), l.cfg.DisableRecase)
	if err != nil {
		return err
	}
	if plan != l.fw.currentInfo {
		return errors.New("upgrade-info.json changed while preparing the upgrade")
	}
	backup, err := l.readPendingBackup(plan)
	if err != nil {
		return err
	}
	if backup == nil {
		return l.doBackup(ctx)
	}
	if filepath.Dir(backup.Directory) != filepath.Clean(l.cfg.DataBackupPath) {
		return fmt.Errorf("pending backup %q in %q is outside the configured backup directory. Restore the original backup directory before retrying", backup.Directory, l.backupRecord(plan))
	}
	if err := removeStaleTempDirs(l.cfg.DataBackupPath, backupTempDirPrefix); err != nil {
		return fmt.Errorf("error while cleaning stale data backup dirs: %w", err)
	}
	l.logger.Info("verifying pending backup and node data", "path", backup.Directory)
	if err := verifyBackup(ctx, backup.Directory, filepath.Join(l.cfg.Home, "data")); err != nil {
		return fmt.Errorf("cannot reuse pending backup %q: %w. Keep %q to prevent the old daemon from starting. See the README recovery steps", backup.Directory, err, l.backupRecord(plan))
	}
	l.logger.Info("reusing verified backup", "path", backup.Directory)
	return nil
}

func openBackupRoot(dir string) (*os.Root, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%q is not a directory", dir)
	}
	return os.OpenRoot(dir)
}

func verifyBackup(ctx context.Context, backupDir, dataDir string) error {
	backup, err := openBackupRoot(backupDir)
	if err != nil {
		return err
	}
	defer backup.Close()
	data, err := openBackupRoot(dataDir)
	if err != nil {
		return err
	}
	defer data.Close()

	return compareBackup(ctx, backup, data, ".", make([]byte, 1024*1024))
}

func compareBackup(ctx context.Context, backup, data *os.Root, path string, buf []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	a, err := backup.Lstat(path)
	if err != nil {
		return err
	}
	b, err := data.Lstat(path)
	if err != nil {
		return err
	}
	if os.SameFile(a, b) {
		return fmt.Errorf("%q is not an independent copy", path)
	}
	if a.Mode() != b.Mode() {
		return fmt.Errorf("different file mode at %q", path)
	}
	switch {
	case a.IsDir():
		left, err := fs.ReadDir(backup.FS(), path)
		if err != nil {
			return err
		}
		right, err := fs.ReadDir(data.FS(), path)
		if err != nil {
			return err
		}
		if len(left) != len(right) {
			return fmt.Errorf("different directory contents at %q", path)
		}
		for i, entry := range left {
			if entry.Name() != right[i].Name() {
				return fmt.Errorf("different directory entries in %q: %q and %q", path, entry.Name(), right[i].Name())
			}
			if err := compareBackup(ctx, backup, data, filepath.Join(path, entry.Name()), buf); err != nil {
				return err
			}
		}
	case a.Mode()&fs.ModeSymlink != 0:
		for _, root := range []*os.Root{backup, data} {
			if _, err := root.Stat(path); err != nil {
				return fmt.Errorf("cannot verify symlink %q within %q: %w", path, root.Name(), err)
			}
		}
		left, err := backup.Readlink(path)
		if err != nil {
			return err
		}
		right, err := data.Readlink(path)
		if err != nil {
			return err
		}
		if left != right {
			return fmt.Errorf("different symlink targets at %q", path)
		}
	case a.Mode().IsRegular():
		if a.Sys().(*syscall.Stat_t).Nlink > 1 {
			return fmt.Errorf("backup file %q has hard links", path)
		}
		if a.Size() != b.Size() {
			return fmt.Errorf("different file sizes at %q", path)
		}
		return compareBackupFile(ctx, backup, data, path, a.Size(), buf)
	default:
		return fmt.Errorf("unsupported file type at %q", path)
	}
	return nil
}

func compareBackupFile(ctx context.Context, backup, data *os.Root, path string, size int64, buf []byte) error {
	left, err := backup.Open(path)
	if err != nil {
		return err
	}
	defer left.Close()
	right, err := data.Open(path)
	if err != nil {
		return err
	}
	defer right.Close()

	for size > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := min(size, int64(len(buf)/2))
		if _, err := io.ReadFull(left, buf[:n]); err != nil {
			return err
		}
		if _, err := io.ReadFull(right, buf[n:2*n]); err != nil {
			return err
		}
		if !bytes.Equal(buf[:n], buf[n:2*n]) {
			return fmt.Errorf("different contents at %q", path)
		}
		size -= n
	}
	return nil
}
