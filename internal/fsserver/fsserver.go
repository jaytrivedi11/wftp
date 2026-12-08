// Package fsserver serves a single directory tree over the SFTP protocol on
// any io.ReadWriteCloser. All paths are confined to the root with os.Root, so
// ".." and symlink escapes cannot leave the shared directory.
package fsserver

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/pkg/sftp"
)

// Server shares one directory.
type Server struct {
	root     *os.Root
	readOnly bool
	// renameMu keeps the "target is free" check and the rename together
	// across all sessions.
	renameMu sync.Mutex
}

// New opens dir as the share root.
func New(dir string, readOnly bool) (*Server, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open share root: %w", err)
	}
	return &Server{root: root, readOnly: readOnly}, nil
}

// Close releases the root directory handle.
func (s *Server) Close() error { return s.root.Close() }

// Serve speaks SFTP on rwc until the peer disconnects. It closes rwc.
func (s *Server) Serve(rwc io.ReadWriteCloser) error {
	h := &handlers{root: s.root, readOnly: s.readOnly, renameMu: &s.renameMu}
	rs := sftp.NewRequestServer(rwc, sftp.Handlers{
		FileGet: h, FilePut: h, FileCmd: h, FileList: h,
	})
	err := rs.Serve()
	_ = rs.Close()
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

type handlers struct {
	root     *os.Root
	readOnly bool
	renameMu *sync.Mutex
}

// rel converts an SFTP path (always rooted at "/") into a root-relative name.
func rel(p string) string {
	p = strings.TrimPrefix(path.Clean("/"+p), "/")
	if p == "" {
		return "."
	}
	return p
}

func mapErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, fs.ErrNotExist):
		return sftp.ErrSSHFxNoSuchFile
	case errors.Is(err, fs.ErrPermission):
		return sftp.ErrSSHFxPermissionDenied
	default:
		return err
	}
}

func (h *handlers) Fileread(r *sftp.Request) (io.ReaderAt, error) {
	f, err := h.root.Open(rel(r.Filepath))
	if err != nil {
		return nil, mapErr(err)
	}
	return f, nil
}

func (h *handlers) Filewrite(r *sftp.Request) (io.WriterAt, error) {
	if h.readOnly {
		return nil, sftp.ErrSSHFxPermissionDenied
	}
	pf := r.Pflags()
	flags := os.O_WRONLY
	if pf.Read {
		flags = os.O_RDWR
	}
	if pf.Append {
		flags |= os.O_APPEND
	}
	if pf.Creat {
		flags |= os.O_CREATE
	}
	if pf.Trunc {
		flags |= os.O_TRUNC
	}
	if pf.Excl {
		flags |= os.O_EXCL
	}
	f, err := h.root.OpenFile(rel(r.Filepath), flags, 0o644)
	if err != nil {
		return nil, mapErr(err)
	}
	return f, nil
}

func (h *handlers) Filecmd(r *sftp.Request) error {
	if h.readOnly {
		return sftp.ErrSSHFxPermissionDenied
	}
	name := rel(r.Filepath)
	switch r.Method {
	case "Setstat":
		return mapErr(h.setstat(name, r))
	case "Rename":
		return mapErr(h.rename(name, rel(r.Target)))
	case "Rmdir", "Remove":
		return mapErr(h.root.Remove(name))
	case "Mkdir":
		return mapErr(h.root.Mkdir(name, 0o755))
	default: // Symlink, Link, StatVFS: deliberately unsupported
		return sftp.ErrSSHFxOpUnsupported
	}
}

// rename implements the plain SFTP rename, which must not replace an existing
// target.
func (h *handlers) rename(from, to string) error {
	h.renameMu.Lock()
	defer h.renameMu.Unlock()
	dst, err := h.root.Lstat(to)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	default:
		// On case-insensitive filesystems "a" -> "A" finds the source itself.
		src, err := h.root.Lstat(from)
		if err != nil {
			return err
		}
		if !os.SameFile(src, dst) {
			return &os.LinkError{Op: "rename", Old: from, New: to, Err: fs.ErrExist}
		}
	}
	return h.root.Rename(from, to)
}

// PosixRename implements posix-rename@openssh.com, where the client explicitly
// asks to replace an existing target.
func (h *handlers) PosixRename(r *sftp.Request) error {
	if h.readOnly {
		return sftp.ErrSSHFxPermissionDenied
	}
	return mapErr(h.root.Rename(rel(r.Filepath), rel(r.Target)))
}

func (h *handlers) setstat(name string, r *sftp.Request) error {
	flags, attrs := r.AttrFlags(), r.Attributes()
	if flags.Size {
		f, err := h.root.OpenFile(name, os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		err = f.Truncate(int64(attrs.Size))
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	}
	if flags.Permissions {
		if err := h.root.Chmod(name, attrs.FileMode().Perm()); err != nil {
			return err
		}
	}
	if flags.Acmodtime {
		at := time.Unix(int64(attrs.Atime), 0)
		mt := time.Unix(int64(attrs.Mtime), 0)
		if err := h.root.Chtimes(name, at, mt); err != nil {
			return err
		}
	}
	return nil // uid/gid changes are ignored on purpose
}

func (h *handlers) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	name := rel(r.Filepath)
	switch r.Method {
	case "List":
		d, err := h.root.Open(name)
		if err != nil {
			return nil, mapErr(err)
		}
		defer d.Close()
		infos, err := d.Readdir(-1)
		if err != nil {
			return nil, mapErr(err)
		}
		return listerAt(infos), nil
	case "Stat":
		fi, err := h.root.Stat(name)
		if err != nil {
			return nil, mapErr(err)
		}
		return listerAt{fi}, nil
	case "Lstat":
		fi, err := h.root.Lstat(name)
		if err != nil {
			return nil, mapErr(err)
		}
		return listerAt{fi}, nil
	default: // Readlink
		return nil, sftp.ErrSSHFxOpUnsupported
	}
}

type listerAt []fs.FileInfo

func (l listerAt) ListAt(ls []fs.FileInfo, offset int64) (int, error) {
	if offset >= int64(len(l)) {
		return 0, io.EOF
	}
	n := copy(ls, l[offset:])
	if n < len(ls) {
		return n, io.EOF
	}
	return n, nil
}
