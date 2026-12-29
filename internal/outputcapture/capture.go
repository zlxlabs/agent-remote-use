// Package outputcapture captures command streams for exec and ego.
package outputcapture

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"unicode/utf8"
)

// Capture retains the first cap bytes in memory and writes the overflow tail
// separately. For overflow or non-UTF-8 output it also writes the full raw stream.
type Capture struct {
	cap          int64
	buf          bytes.Buffer
	file         *os.File
	complete     *os.File
	path         string
	completePath string
	total        int64
	err          error
	// didOverflow 在首次溢出时置位；close 后 file 置 nil，溢出事实仍保留。
	didOverflow bool
	utf8OK      bool
	pending     []byte
}

func New(path, completePath string, cap int64) *Capture {
	return &Capture{path: path, completePath: completePath, cap: cap, utf8OK: true}
}

func (w *Capture) noteUTF8(p []byte) {
	if !w.utf8OK {
		return
	}
	data := p
	if len(w.pending) > 0 {
		data = append(append([]byte{}, w.pending...), p...)
		w.pending = nil
	}
	for len(data) > 0 {
		if !utf8.FullRune(data) {
			w.pending = append([]byte(nil), data...)
			return
		}
		r, size := utf8.DecodeRune(data)
		if r == utf8.RuneError && size == 1 {
			w.utf8OK = false
			w.pending = nil
			return
		}
		data = data[size:]
	}
}

func (w *Capture) Write(p []byte) (int, error) {
	w.total += int64(len(p))
	w.noteUTF8(p)
	if w.err != nil {
		return 0, w.err
	}
	if w.file != nil {
		if _, w.err = w.file.Write(p); w.err != nil {
			return len(p), w.err
		}
		if w.complete != nil {
			_, w.err = w.complete.Write(p)
		}
		return len(p), w.err
	}
	if int64(w.buf.Len())+int64(len(p)) <= w.cap {
		w.buf.Write(p)
		return len(p), nil
	}
	take := w.cap - int64(w.buf.Len())
	w.buf.Write(p[:take])
	if err := os.MkdirAll(filepath.Dir(w.path), 0o700); err != nil {
		w.err = err
		return len(p), w.err
	}
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		w.err = err
		return len(p), w.err
	}
	w.file = f
	w.didOverflow = true
	if w.completePath != "" {
		cf, err := os.OpenFile(w.completePath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
		if err != nil {
			w.err = err
			return len(p), w.err
		}
		w.complete = cf
		if _, w.err = cf.Write(w.buf.Bytes()); w.err != nil {
			return len(p), w.err
		}
		if _, w.err = cf.Write(p[take:]); w.err != nil {
			return len(p), w.err
		}
	}
	_, w.err = f.Write(p[take:])
	return len(p), w.err
}

func (w *Capture) TotalBytes() int64 { return w.total }

func (w *Capture) OverflowPath() string {
	if !w.didOverflow {
		return ""
	}
	return w.path
}

func (w *Capture) validUTF8() bool { return w.utf8OK && len(w.pending) == 0 }

func (w *Capture) Encoding() string {
	if w.validUTF8() {
		return "utf-8"
	}
	return "binary"
}

func (w *Capture) InlineText() string {
	if !w.validUTF8() {
		return ""
	}
	b := w.buf.Bytes()
	if !w.didOverflow {
		return string(b)
	}
	for len(b) > 0 && !utf8.Valid(b) {
		b = b[:len(b)-1]
	}
	return string(b)
}

func (w *Capture) CompleteFilePath() string {
	if w.completePath == "" || (!w.didOverflow && w.validUTF8()) {
		return ""
	}
	return w.completePath
}

func (w *Capture) Close() error {
	if !w.validUTF8() && w.complete == nil && w.completePath != "" {
		if err := os.MkdirAll(filepath.Dir(w.completePath), 0o700); err != nil {
			w.err = errors.Join(w.err, err)
		} else if cf, err := os.OpenFile(w.completePath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600); err != nil {
			w.err = errors.Join(w.err, err)
		} else {
			_, werr := cf.Write(w.buf.Bytes())
			w.err = errors.Join(w.err, werr, cf.Close())
		}
	}
	if w.file != nil {
		w.err = errors.Join(w.err, w.file.Close())
		w.file = nil
	}
	if w.complete != nil {
		w.err = errors.Join(w.err, w.complete.Close())
		w.complete = nil
	}
	return w.err
}
