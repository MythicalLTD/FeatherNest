package manager

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/apex/log"

	"github.com/mythicalltd/feathernest/internal/backup"
	"github.com/mythicalltd/feathernest/internal/engine"
	"github.com/mythicalltd/feathernest/internal/store"
)

// ErrBackupNotFound is returned for an unknown backup ID.
var ErrBackupNotFound = errors.New("backup not found")

func newBackupID() string {
	return time.Now().UTC().Format("20060102T150405Z") + "-" + strings.ToLower(engine.Password(6))
}

// Backup dumps the instance. With wait=false it returns the pending record
// and finishes in the background.
func (m *Manager) Backup(ctx context.Context, id string, wait bool) (*store.Backup, error) {
	inst, err := m.store.Get(id)
	if err != nil {
		return nil, err
	}
	unlock, ok := m.lock(id)
	if !ok {
		return nil, ErrBusy
	}
	if err := m.requireRunning(ctx, id); err != nil {
		unlock()
		return nil, err
	}
	eng, _ := engine.Get(inst.Engine)
	b := store.Backup{ID: newBackupID(), Engine: inst.Engine, CreatedAt: time.Now().UTC()}
	if _, err := m.store.Update(id, func(i *store.Instance) error {
		i.Backups = append(i.Backups, b)
		return nil
	}); err != nil {
		unlock()
		return nil, err
	}
	run := func(ctx context.Context) (*store.Backup, error) {
		defer unlock()
		res, err := m.backups.Write(ctx, id, b.ID, eng.DumpExtension(), func(w io.Writer) error {
			return eng.Backup(ctx, m.host(inst), inst, w)
		})
		var out store.Backup
		_, uerr := m.store.Update(id, func(i *store.Instance) error {
			for k := range i.Backups {
				if i.Backups[k].ID != b.ID {
					continue
				}
				if res != nil {
					i.Backups[k].Size, i.Backups[k].Checksum, i.Backups[k].Location = res.Size, res.Checksum, res.Location
					// A failed S3 upload still leaves a usable local copy.
					i.Backups[k].Completed = true
				}
				if err != nil {
					i.Backups[k].Error = err.Error()
				}
				out = i.Backups[k]
			}
			return nil
		})
		if err != nil {
			log.WithField("instance", id).WithError(err).Error("backup failed")
			if res == nil {
				return &out, fmt.Errorf("backup failed: %w", err)
			}
		}
		if uerr != nil {
			return &out, uerr
		}
		m.prune(context.Background(), id, eng.DumpExtension())
		log.WithField("instance", id).WithField("backup", b.ID).Info("backup completed")
		return &out, nil
	}
	if !wait {
		go func() {
			bctx, cancel := context.WithTimeout(context.Background(), 6*time.Hour)
			defer cancel()
			_, _ = run(bctx)
		}()
		return &b, nil
	}
	return run(ctx)
}

// prune deletes the oldest completed backups beyond the retention count.
func (m *Manager) prune(ctx context.Context, id, ext string) {
	keep := m.cfg.Backups.Keep
	if keep <= 0 {
		return
	}
	inst, err := m.store.Get(id)
	if err != nil {
		return
	}
	var done []store.Backup
	for _, b := range inst.Backups {
		if b.Completed {
			done = append(done, b)
		}
	}
	if len(done) <= keep {
		return
	}
	sort.Slice(done, func(a, b int) bool { return done[a].CreatedAt.Before(done[b].CreatedAt) })
	for _, b := range done[:len(done)-keep] {
		if err := m.DeleteBackup(ctx, id, b.ID); err != nil {
			log.WithField("instance", id).WithError(err).Warn("could not prune backup")
		}
	}
}

// Backups lists an instance's backups, newest first.
func (m *Manager) Backups(id string) ([]store.Backup, error) {
	inst, err := m.store.Get(id)
	if err != nil {
		return nil, err
	}
	out := append([]store.Backup(nil), inst.Backups...)
	sort.Slice(out, func(a, b int) bool { return out[a].CreatedAt.After(out[b].CreatedAt) })
	return out, nil
}

func findBackup(inst *store.Instance, backupID string) (store.Backup, bool) {
	for _, b := range inst.Backups {
		if b.ID == backupID {
			return b, true
		}
	}
	return store.Backup{}, false
}

// DeleteBackup removes one backup.
func (m *Manager) DeleteBackup(ctx context.Context, id, backupID string) error {
	inst, err := m.store.Get(id)
	if err != nil {
		return err
	}
	if _, ok := findBackup(inst, backupID); !ok {
		return ErrBackupNotFound
	}
	eng, _ := engine.Get(inst.Engine)
	if err := m.backups.Delete(ctx, id, backupID, eng.DumpExtension()); err != nil {
		return err
	}
	_, err = m.store.Update(id, func(i *store.Instance) error {
		out := i.Backups[:0]
		for _, b := range i.Backups {
			if b.ID != backupID {
				out = append(out, b)
			}
		}
		i.Backups = out
		return nil
	})
	return err
}

// OpenBackup returns the compressed archive for download.
func (m *Manager) BackupPath(id, backupID string) (string, error) {
	inst, err := m.store.Get(id)
	if err != nil {
		return "", err
	}
	b, ok := findBackup(inst, backupID)
	if !ok || !b.Completed {
		return "", ErrBackupNotFound
	}
	eng, _ := engine.Get(inst.Engine)
	return m.backups.Path(id, backupID, eng.DumpExtension()), nil
}

// Restore replaces the instance data with a stored backup (backupID) or
// with an uploaded gzip archive (upload). Exactly one must be set.
func (m *Manager) Restore(ctx context.Context, id, backupID string, upload io.Reader) (*store.Instance, error) {
	inst, err := m.store.Get(id)
	if err != nil {
		return nil, err
	}
	eng, _ := engine.Get(inst.Engine)
	unlock, ok := m.lock(id)
	if !ok {
		return nil, ErrBusy
	}
	defer unlock()
	if err := m.requireRunning(ctx, id); err != nil {
		return nil, err
	}
	var src io.ReadCloser
	switch {
	case backupID != "" && upload == nil:
		b, ok := findBackup(inst, backupID)
		if !ok || !b.Completed {
			return nil, ErrBackupNotFound
		}
		if b.Engine != inst.Engine {
			return nil, Invalid("backup was made by %s and cannot be restored into %s", b.Engine, inst.Engine)
		}
		if err := m.backups.VerifyLocal(id, b.ID, eng.DumpExtension(), b.Checksum); err != nil {
			return nil, err
		}
		src, err = m.backups.Open(ctx, id, b.ID, eng.DumpExtension(), b.Checksum)
	case backupID == "" && upload != nil:
		src, err = backup.Decompress(io.NopCloser(upload), "")
	default:
		return nil, Invalid("give either backup_id or an uploaded archive")
	}
	if err != nil {
		return nil, err
	}
	defer src.Close()
	prev := inst.State
	if _, err := m.store.Update(id, func(i *store.Instance) error { i.State = store.StateRestoring; return nil }); err != nil {
		return nil, err
	}
	rerr := eng.Restore(ctx, m.host(inst), inst, src)
	if rerr == nil {
		rerr = m.waitReady(ctx, inst)
	}
	updated, err := m.store.Update(id, func(i *store.Instance) error {
		i.State = prev
		if rerr != nil {
			i.StateReason = "last restore failed: " + rerr.Error()
		} else {
			i.StateReason = ""
		}
		return nil
	})
	if rerr != nil {
		return nil, fmt.Errorf("restore failed: %w", rerr)
	}
	log.WithField("instance", id).WithField("backup", backupID).Info("restore completed")
	return updated, err
}
