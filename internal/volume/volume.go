// Package volume prepares the per-instance data directories and enforces
// disk limits.
//
// In loop mode every instance gets its own sparse ext4 image mounted at
// <volumes>/<id>, so the filesystem refuses writes past the limit. In soft
// mode the data lives in a plain directory and the manager measures it
// periodically. The container always mounts <volumes>/<id>/data, never the
// mount root, so lost+found never ends up inside a database data directory.
package volume

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/mythicalltd/feathernest/internal/config"
)

// Manager creates and removes instance volumes.
type Manager struct {
	root string
	mode string
}

// New returns a volume manager rooted at dir.
func New(dir, mode string) (*Manager, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if mode == config.QuotaLoop {
		for _, bin := range []string{"mkfs.ext4", "mount", "umount", "losetup", "resize2fs", "e2fsck"} {
			if _, err := exec.LookPath(bin); err != nil {
				return nil, fmt.Errorf("quota_mode loop needs %s: %w", bin, err)
			}
		}
	}
	return &Manager{root: dir, mode: mode}, nil
}

// Mode returns the quota mode.
func (m *Manager) Mode() string { return m.mode }

func (m *Manager) mountPoint(id string) string { return filepath.Join(m.root, id) }
func (m *Manager) image(id string) string      { return filepath.Join(m.root, id+".img") }

// DataPath is the directory bind-mounted into the container.
func (m *Manager) DataPath(id string) string { return filepath.Join(m.mountPoint(id), "data") }

// ConfigPath is a host directory for generated engine config files. It lives
// outside the data mount so it never counts against the quota.
func (m *Manager) ConfigPath(id string) string { return filepath.Join(m.root, ".config", id) }

// Create prepares a volume of sizeMB.
func (m *Manager) Create(ctx context.Context, id string, sizeMB int64) error {
	mp := m.mountPoint(id)
	if err := os.MkdirAll(mp, 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(m.ConfigPath(id), 0o755); err != nil {
		return err
	}
	if m.mode == config.QuotaLoop && sizeMB > 0 {
		img := m.image(id)
		if _, err := os.Stat(img); errors.Is(err, fs.ErrNotExist) {
			f, err := os.OpenFile(img, os.O_CREATE|os.O_RDWR|os.O_EXCL, 0o600)
			if err != nil {
				return err
			}
			if err := f.Truncate(sizeMB * 1024 * 1024); err != nil {
				f.Close()
				return err
			}
			f.Close()
			if out, err := exec.CommandContext(ctx, "mkfs.ext4", "-q", "-F", "-m", "0", "-L", "fn-"+short(id), img).CombinedOutput(); err != nil {
				return fmt.Errorf("mkfs.ext4: %v: %s", err, strings.TrimSpace(string(out)))
			}
		}
		if err := m.Mount(ctx, id); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(m.DataPath(id), 0o755); err != nil {
		return err
	}
	return nil
}

func short(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// HasImage reports whether this volume is backed by a loop image.
func (m *Manager) HasImage(id string) bool {
	_, err := os.Stat(m.image(id))
	return err == nil
}

// Mount mounts the loop image when it is not mounted already.
func (m *Manager) Mount(ctx context.Context, id string) error {
	if !m.HasImage(id) {
		return nil
	}
	mp := m.mountPoint(id)
	if mounted(mp) {
		return nil
	}
	if err := os.MkdirAll(mp, 0o700); err != nil {
		return err
	}
	if out, err := exec.CommandContext(ctx, "mount", "-o", "loop,noatime", m.image(id), mp).CombinedOutput(); err != nil {
		return fmt.Errorf("mount %s: %v: %s", id, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Resize grows a loop image online. Shrinking is refused because it can
// destroy data.
func (m *Manager) Resize(ctx context.Context, id string, sizeMB int64) error {
	if !m.HasImage(id) {
		return nil
	}
	img := m.image(id)
	st, err := os.Stat(img)
	if err != nil {
		return err
	}
	want := sizeMB * 1024 * 1024
	if want < st.Size() {
		return errors.New("disk limit can only be increased for loop-backed volumes")
	}
	// Even when the image already has the right size (an earlier attempt
	// may have grown the file but not the filesystem) resize2fs runs, and is
	// a no-op when there is nothing to do.
	if want > st.Size() {
		if err := os.Truncate(img, want); err != nil {
			return err
		}
	}
	out, err := exec.CommandContext(ctx, "losetup", "-j", img).Output()
	if err != nil {
		return fmt.Errorf("losetup -j: %w", err)
	}
	dev := strings.SplitN(strings.TrimSpace(string(out)), ":", 2)[0]
	if dev == "" {
		return errors.New("volume image is not attached to a loop device")
	}
	if out, err := exec.CommandContext(ctx, "losetup", "-c", dev).CombinedOutput(); err != nil {
		return fmt.Errorf("losetup -c: %v: %s", err, strings.TrimSpace(string(out)))
	}
	if out, err := exec.CommandContext(ctx, "resize2fs", dev).CombinedOutput(); err != nil {
		return fmt.Errorf("resize2fs: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Unmount detaches a loop-backed volume. The container must be stopped.
func (m *Manager) Unmount(ctx context.Context, id string) error {
	mp := m.mountPoint(id)
	if !mounted(mp) {
		return nil
	}
	if out, err := exec.CommandContext(ctx, "umount", mp).CombinedOutput(); err != nil {
		return fmt.Errorf("umount %s: %v: %s", id, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// ResizeOffline grows the filesystem while it is unmounted. It is the
// fallback for hosts where online resizing is not permitted. The caller
// must stop the container first; the volume is mounted again afterwards.
func (m *Manager) ResizeOffline(ctx context.Context, id string, sizeMB int64) error {
	if !m.HasImage(id) {
		return nil
	}
	if err := m.Unmount(ctx, id); err != nil {
		return err
	}
	img := m.image(id)
	if st, err := os.Stat(img); err == nil && st.Size() < sizeMB*1024*1024 {
		if err := os.Truncate(img, sizeMB*1024*1024); err != nil {
			return err
		}
	}
	// e2fsck exits 1 when it fixed something, which is fine before a resize.
	if out, err := exec.CommandContext(ctx, "e2fsck", "-f", "-y", img).CombinedOutput(); err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() > 1 {
			return fmt.Errorf("e2fsck: %v: %s", err, strings.TrimSpace(string(out)))
		}
	}
	if out, err := exec.CommandContext(ctx, "resize2fs", img).CombinedOutput(); err != nil {
		return fmt.Errorf("resize2fs: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return m.Mount(ctx, id)
}

// Remove unmounts and deletes everything that belongs to the volume.
func (m *Manager) Remove(ctx context.Context, id string) error {
	mp := m.mountPoint(id)
	if mounted(mp) {
		if out, err := exec.CommandContext(ctx, "umount", mp).CombinedOutput(); err != nil {
			// A lazy unmount lets us clean up even if something still holds
			// a file open; the kernel detaches it once released.
			if out2, err2 := exec.CommandContext(ctx, "umount", "-l", mp).CombinedOutput(); err2 != nil {
				return fmt.Errorf("umount %s: %v: %s / %s", id, err, strings.TrimSpace(string(out)), strings.TrimSpace(string(out2)))
			}
		}
	}
	if err := os.RemoveAll(mp); err != nil {
		return err
	}
	if err := os.RemoveAll(m.ConfigPath(id)); err != nil {
		return err
	}
	if err := os.Remove(m.image(id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// Usage returns used and total bytes. Total is 0 when the volume has no
// filesystem-level limit.
func (m *Manager) Usage(id string) (used, total uint64, err error) {
	mp := m.mountPoint(id)
	if m.HasImage(id) && mounted(mp) {
		var st syscall.Statfs_t
		if err := syscall.Statfs(mp, &st); err != nil {
			return 0, 0, err
		}
		total = st.Blocks * uint64(st.Bsize)
		used = (st.Blocks - st.Bfree) * uint64(st.Bsize)
		return used, total, nil
	}
	err = filepath.WalkDir(m.DataPath(id), func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type().IsRegular() {
			if info, err := d.Info(); err == nil {
				used += uint64(info.Size())
			}
		}
		return nil
	})
	return used, 0, err
}

// mounted reports whether path is a mount point.
func mounted(path string) bool {
	abs, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) > 4 && unescape(fields[4]) == abs {
			return true
		}
	}
	return false
}

func unescape(s string) string {
	return strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`).Replace(s)
}
