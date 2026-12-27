package main

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
)

// ---------------------------------------------------------------------------
// Copying and zipping what is on Drive
//
// Within an account Google copies the files itself. Between accounts, and into a
// zip, they pass through this Mac's memory, never through its disk.
// ---------------------------------------------------------------------------

// packed is a file or folder found below what was picked.
type packed struct {
	n     *Node
	parts []string // where it goes, below the destination
}

// gather finds everything in the picked files and folders, folders before what is
// in them. left counts what Drive has there but can't hand out: Google Docs, shortcuts.
func gather(ctx context.Context, d zipDrive, ids []string) (all []packed, left int, err error) {
	var top []*Node
	for _, id := range ids {
		n, err := d.Get(ctx, id)
		if errors.Is(err, errNotFound) {
			left++
			continue
		} else if err != nil {
			return nil, 0, err
		}
		top = append(top, n)
	}
	var walk func(kids []*Node, at []string) error
	walk = func(kids []*Node, at []string) error {
		dedupe(kids)
		slices.SortFunc(kids, func(a, b *Node) int { return strings.Compare(a.Name, b.Name) })
		for _, n := range kids {
			if n.Shortcut { // could lead back to where it is
				left++
				continue
			}
			p := packed{n, append(slices.Clone(at), n.Name)}
			all = append(all, p)
			if !n.IsDir {
				continue
			}
			in, err := d.List(ctx, n.ID)
			if err != nil {
				return err
			}
			every, err := d.Contents(ctx, n.ID)
			if err != nil {
				return err
			}
			left += max(0, len(every)-len(in))
			if err := walk(in, p.parts); err != nil {
				return err
			}
		}
		return nil
	}
	err = walk(top, nil)
	return all, left, err
}

func (u *Unzipper) found(j *UnzipJob, all []packed, left int) {
	u.set(j, func() {
		for _, p := range all {
			if !p.n.IsDir {
				j.Files++
				j.Total += p.n.Size
			}
		}
		j.State = "running"
		if left > 0 {
			j.Skipped = append(j.Skipped, fmt.Sprintf("Google Docs and shortcuts can't be included (%d)", left))
		}
	})
}

// Copy copies files and folders into a folder of the same or another account.
func (u *Unzipper) Copy(acct string, ids []string, to, parent string) (*UnzipJob, error) {
	from, dest := u.drives(acct), u.drives(to)
	if from == nil || dest == nil {
		return nil, errors.New("That Google account isn't signed in.")
	}
	if parent == "" || len(ids) == 0 || ids[0] == "" {
		return nil, errors.New("Nothing to copy.")
	}
	j := &UnzipJob{Kind: "copy", Account: to, Parent: parent}
	u.begin(j, func(ctx context.Context) error { return u.copy(ctx, from, dest, acct == to, j, ids) })
	return j, nil
}

func (u *Unzipper) copy(ctx context.Context, from, dest zipDrive, same bool, j *UnzipJob, ids []string) error {
	all, left, err := gather(ctx, from, ids)
	if err != nil {
		return err
	}
	// Into itself it would never end, and Google's own copies would be copied too.
	for _, p := range all {
		if same && p.n.ID == j.Parent {
			return errors.New("A folder can't be copied into itself.")
		}
	}
	if len(all) > 0 {
		u.set(j, func() {
			j.Zip = all[0].n.Name
			if n := len(ids); n > 1 {
				j.Zip = fmt.Sprintf("%d items", n)
			}
		})
	}
	u.found(j, all, left)
	u.set(j, func() { j.FolderID = j.Parent }) // the mount is refreshed at the end
	folders := map[string]string{"": j.Parent}
	var files []packed
	for _, p := range all {
		if !p.n.IsDir {
			files = append(files, p)
			continue
		}
		in := folders[strings.Join(p.parts[:len(p.parts)-1], "/")]
		f, err := dest.Mkdir(ctx, in, p.n.Name)
		if err != nil {
			return err
		}
		folders[strings.Join(p.parts, "/")] = f.ID
	}

	wctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	work := make(chan packed)
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			for p := range work {
				if wctx.Err() != nil {
					continue
				}
				in := folders[strings.Join(p.parts[:len(p.parts)-1], "/")]
				u.set(j, func() { j.Current = strings.Join(p.parts, "/") })
				var err error
				if same {
					if _, err = dest.Copy(wctx, p.n.ID, in, p.n.Name); err == nil {
						j.done.Add(p.n.Size)
					}
				} else {
					err = u.carry(wctx, from, dest, j, p.n, in)
				}
				var ee *entryError
				switch {
				case err == nil:
					u.set(j, func() { j.FilesDone++ })
				case errors.As(err, &ee):
					u.set(j, func() { j.Skipped = append(j.Skipped, p.n.Name+": "+ee.msg) })
				default:
					stop(err)
				}
			}
		})
	}
	for _, p := range files {
		work <- p
	}
	close(work)
	wg.Wait()
	return context.Cause(wctx)
}

// carry takes one file from an account to another.
func (u *Unzipper) carry(ctx context.Context, from, dest zipDrive, j *UnzipJob, n *Node, parent string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	src := io.NewSectionReader(newZipSource(ctx, from, n.ID, n.Size), 0, n.Size)
	var sent int64
	got, err := dest.Upload(ctx, parent, n.Name, n.Size, n.MTime, src, func(k int64) {
		sent += k
		j.done.Add(k)
	})
	if err == nil && got.MD5 != "" && n.MD5 != "" && got.MD5 != n.MD5 {
		if err = dest.Trash(ctx, got.ID); err == nil {
			err = &entryError{"didn't arrive intact, skipped"}
		}
	}
	if err != nil {
		j.done.Add(-sent)
	}
	return err
}

// Zip puts files and folders into one new zip, as they are: films don't get any
// smaller, and this way its size is known before the upload begins.
func (u *Unzipper) Zip(acct string, ids []string, parent, name string) (*UnzipJob, error) {
	d := u.drives(acct)
	if d == nil {
		return nil, errors.New("That Google account isn't signed in.")
	}
	if parent == "" || name == "" || len(ids) == 0 || ids[0] == "" {
		return nil, errors.New("Nothing to put in a zip.")
	}
	j := &UnzipJob{Kind: "zip", Account: acct, Parent: parent, Zip: name}
	u.begin(j, func(ctx context.Context) error { return u.pack(ctx, d, j, ids) })
	return j, nil
}

func (u *Unzipper) pack(ctx context.Context, d zipDrive, j *UnzipJob, ids []string) error {
	all, left, err := gather(ctx, d, ids)
	if err != nil {
		return err
	}
	if len(all) == 0 {
		return errors.New("There is nothing in it that can go into a zip.")
	}
	u.found(j, all, left)

	var size counter
	zeros := make([]byte, 1<<20)
	if err := writeZip(&size, all, func(n *Node, w io.Writer) (uint32, error) {
		for left := n.Size; left > 0; left -= min(left, int64(len(zeros))) {
			if _, err := w.Write(zeros[:min(left, int64(len(zeros)))]); err != nil {
				return 0, err
			}
		}
		return 0, nil
	}); err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pr, pw := io.Pipe()
	defer pr.Close()
	go func() {
		pw.CloseWithError(writeZip(pw, all, func(n *Node, w io.Writer) (uint32, error) {
			u.set(j, func() { j.Current = n.Name })
			sum := crc32.NewIEEE()
			src := io.NewSectionReader(newZipSource(ctx, d, n.ID, n.Size), 0, n.Size)
			got, err := io.CopyBuffer(io.MultiWriter(w, sum, progressWriter{j}), struct{ io.Reader }{src}, make([]byte, 1<<20))
			if err == nil && got != n.Size {
				err = &downloadError{io.ErrUnexpectedEOF}
			}
			u.set(j, func() { j.FilesDone++ })
			return sum.Sum32(), err
		}))
	}()
	made, err := d.Upload(ctx, j.Parent, j.Zip, int64(size), time.Time{}, pr, nil)
	if err != nil {
		return err
	}
	u.set(j, func() { j.FolderID = made.ID })
	return nil
}

type counter int64

func (c *counter) Write(p []byte) (int, error) { *c += counter(len(p)); return len(p), nil }

type progressWriter struct{ j *UnzipJob }

func (w progressWriter) Write(p []byte) (int, error) { w.j.done.Add(int64(len(p))); return len(p), nil }

// writeZip writes a zip of files that aren't compressed. data writes a file's
// content and returns its checksum, which follows the content in the zip.
func writeZip(w io.Writer, all []packed, data func(*Node, io.Writer) (uint32, error)) error {
	zw := zip.NewWriter(w)
	for _, p := range all {
		h := &zip.FileHeader{Name: path.Join(p.parts...), Method: zip.Store, Modified: p.n.MTime, Flags: 0x800}
		if p.n.IsDir {
			h.Name += "/"
			if _, err := zw.CreateHeader(h); err != nil {
				return err
			}
			continue
		}
		h.Flags |= 0x8 // the checksum comes after the content
		h.CompressedSize64, h.UncompressedSize64 = uint64(p.n.Size), uint64(p.n.Size)
		h.SetMode(0o644)
		// CreateRaw writes no date by itself.
		h.ModifiedDate, h.ModifiedTime = dosTime(p.n.MTime)
		fw, err := zw.CreateRaw(h)
		if err != nil {
			return err
		}
		if h.CRC32, err = data(p.n, fw); err != nil {
			return err
		}
	}
	return zw.Close()
}

func dosTime(t time.Time) (date, clock uint16) {
	t = t.Local()
	if t.Year() < 1980 {
		return 1<<5 | 1, 0
	}
	return uint16(t.Day() + int(t.Month())<<5 + (t.Year()-1980)<<9), uint16(t.Second()/2 + t.Minute()<<5 + t.Hour()<<11)
}
