package database

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/fanboykun/turso-sync-gateway/internal/store"
)

// ErrNoFiles means that there is nothing to back up: the database was never
// used, or its files are on another machine.
var ErrNoFiles = errors.New("the database has no files here")

// Backup writes the files of a tenant's database to a .tar.gz. The lock makes
// it consistent, because tursodb writes only while it handles a request. It
// copies the files as they are, since tursodb serves a database that is missing
// its log as empty.
func (m *Manager) Backup(t store.Tenant, target string) (err error) {
	up, ok := m.upstreams.Get(t.Upstream)
	if !ok || up.DataDir == "" {
		return ErrNoFiles
	}
	e := m.entry(t)
	e.data.Lock()
	defer e.data.Unlock()

	dir := filepath.Join(up.DataDir, t.Database())
	files, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return ErrNoFiles
	}
	if err != nil {
		return err
	}
	tmp := target + ".part"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			out.Close()
			os.Remove(tmp)
		}
	}()
	gz := gzip.NewWriter(out)
	tw := tar.NewWriter(gz)
	for _, f := range files {
		if f.Type().IsRegular() {
			if err := addFile(tw, filepath.Join(dir, f.Name())); err != nil {
				return err
			}
		}
	}
	for _, step := range []func() error{tw.Close, gz.Close, out.Sync, out.Close} {
		if err := step(); err != nil {
			return err
		}
	}
	return os.Rename(tmp, target)
}

func addFile(tw *tar.Writer, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if err := tw.WriteHeader(&tar.Header{Name: info.Name(), Mode: 0o600, Size: info.Size(), ModTime: info.ModTime()}); err != nil {
		return err
	}
	_, err = io.Copy(tw, f)
	return err
}

// Restore unpacks a backup as the database called name. It never replaces an
// existing one.
func Restore(archive, dataDir, name string) error {
	target := filepath.Join(dataDir, name)
	if _, err := os.Stat(target); !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s already exists", target)
	}
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("%s: %w", archive, err)
	}
	// The dot keeps tursodb from ever serving a half-unpacked database.
	part := filepath.Join(dataDir, "."+name+".part")
	if err := os.RemoveAll(part); err != nil {
		return err
	}
	if err := os.MkdirAll(part, 0o700); err != nil {
		return err
	}
	defer os.RemoveAll(part)
	found := false
	for tr := tar.NewReader(gz); ; {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("%s: %w", archive, err)
		}
		if h.Typeflag != tar.TypeReg || !strings.HasPrefix(h.Name, "data") || strings.ContainsAny(h.Name, `/\:`) {
			return fmt.Errorf("%s: unexpected entry %q", archive, h.Name)
		}
		if err := extract(filepath.Join(part, h.Name), tr); err != nil {
			return err
		}
		found = found || h.Name == "data"
	}
	if !found {
		return fmt.Errorf("%s holds no database", archive)
	}
	return os.Rename(part, target)
}

func extract(path string, src io.Reader) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, src)
	return errors.Join(err, f.Close())
}
