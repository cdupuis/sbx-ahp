// Package token manages the gateway's bearer token and the other private files
// sbx-ahp keeps: the cloud PAT file and the installation id.
package token

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	prefix     = "sbxahp_"
	randomLen  = 32
	encodedLen = 43 // unpadded base64url of 32 bytes
)

// Generate returns a new token: sbxahp_ and 43 base64url characters.
func Generate() (string, error) {
	b := make([]byte, randomLen)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return prefix + base64.RawURLEncoding.EncodeToString(b), nil
}

// Valid reports whether s has the token format.
func Valid(s string) bool {
	if len(s) != len(prefix)+encodedLen || !strings.HasPrefix(s, prefix) {
		return false
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(s[len(prefix):])
	return err == nil && len(b) == randomLen
}

// Equal compares a presented token with the expected one in time that does
// not depend on either value or its length.
func Equal(presented, expected string) bool {
	p := sha256.Sum256([]byte(presented))
	e := sha256.Sum256([]byte(expected))
	return subtle.ConstantTimeCompare(p[:], e[:]) == 1
}

// UnsafeError reports a private file or directory that others can read or
// that another user owns.
type UnsafeError struct {
	Path   string
	Reason string
	Fix    string
}

func (e *UnsafeError) Error() string {
	if e.Fix == "" {
		return fmt.Sprintf("%s %s", e.Path, e.Reason)
	}
	return fmt.Sprintf("%s %s; fix it with: %s", e.Path, e.Reason, e.Fix)
}

// ErrMalformed marks a private file whose content has the wrong format.
var ErrMalformed = errors.New("malformed")

func checkPrivate(path string, info fs.FileInfo) error {
	mode := info.Mode().Perm()
	if mode&0o077 != 0 {
		want := "600"
		if info.IsDir() {
			want = "700"
		}
		return &UnsafeError{Path: path, Reason: fmt.Sprintf("has mode %#o, which grants access to other users", mode),
			Fix: "chmod " + want + " " + shellQuote(path)}
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return &UnsafeError{Path: path, Reason: "has no owner information"}
	}
	if int(st.Uid) != os.Geteuid() {
		return &UnsafeError{Path: path, Reason: fmt.Sprintf("is owned by uid %d, not the current user", st.Uid),
			Fix: "chown $(id -u) " + shellQuote(path)}
	}
	return nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func checkDir(dir string) error {
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return &UnsafeError{Path: dir, Reason: "is not a directory"}
	}
	return checkPrivate(dir, info)
}

// ReadPrivate reads a file of at most max bytes after checking that it and its
// directory belong to the current user and grant nothing to others. It refuses
// a symbolic link as the file itself.
func ReadPrivate(path string, max int64) ([]byte, error) {
	if err := checkDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	return ReadOwn(path, max)
}

// ReadOwn is ReadPrivate without the directory check, for secrets such as a
// TLS key that tools keep beside public files.
func ReadOwn(path string, max int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, &UnsafeError{Path: path, Reason: "is a symbolic link"}
		}
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, &UnsafeError{Path: path, Reason: "is not a regular file"}
	}
	if err := checkPrivate(path, info); err != nil {
		return nil, err
	}
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("%s: %w: longer than %d bytes", path, ErrMalformed, max)
	}
	return b, nil
}

// ensureDir creates dir with mode 0700 when it is missing, then checks it.
func ensureDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return checkDir(dir)
}

// createPrivate writes content to a new file with mode 0600. It returns an
// error matching fs.ErrExist when the file already exists.
func createPrivate(path string, content []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(content); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	return f.Close()
}

// oneLine returns the content without one optional trailing newline, and
// fails if anything else surrounds the value.
func oneLine(path string, b []byte) (string, error) {
	b = bytes.TrimSuffix(b, []byte("\n"))
	if len(b) == 0 || bytes.ContainsAny(b, "\r\n\t ") {
		return "", fmt.Errorf("%s: %w: must hold exactly one value and an optional newline", path, ErrMalformed)
	}
	return string(b), nil
}

// Load reads the token file.
func Load(path string) (string, error) {
	b, err := ReadPrivate(path, 256)
	if err != nil {
		return "", err
	}
	tok, err := oneLine(path, b)
	if err != nil {
		return "", err
	}
	if !Valid(tok) {
		return "", fmt.Errorf("%s: %w: not an sbx-ahp token", path, ErrMalformed)
	}
	return tok, nil
}

// LoadOrCreate reads the token file, creating it with a new token if it does
// not exist.
func LoadOrCreate(path string) (string, error) {
	tok, err := Load(path)
	if !errors.Is(err, fs.ErrNotExist) {
		return tok, err
	}
	if err := ensureDir(filepath.Dir(path)); err != nil {
		return "", err
	}
	tok, err = Generate()
	if err != nil {
		return "", err
	}
	if err := createPrivate(path, []byte(tok+"\n")); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return Load(path)
		}
		return "", err
	}
	return tok, nil
}

// Rotate replaces the token file with a new token, atomically.
func Rotate(path string) (string, error) {
	tok, err := Generate()
	if err != nil {
		return "", err
	}
	if err := ReplacePrivate(path, []byte(tok+"\n")); err != nil {
		return "", err
	}
	return tok, nil
}

// ReplacePrivate atomically replaces path with a 0600 file holding content,
// creating its directory with mode 0700 when it is missing.
func ReplacePrivate(path string, content []byte) error {
	dir := filepath.Dir(path)
	if err := ensureDir(dir); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(content); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Fingerprint identifies one version of a file, so a watcher can tell when it
// was replaced or rewritten.
type Fingerprint struct {
	Ino     uint64
	Size    int64
	ModTime time.Time
}

// Stat returns the file's fingerprint.
func Stat(path string) (Fingerprint, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return Fingerprint{}, err
	}
	fp := Fingerprint{Size: info.Size(), ModTime: info.ModTime()}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		fp.Ino = uint64(st.Ino)
	}
	return fp, nil
}

// LoadPAT reads a Docker personal access token from its private file.
func LoadPAT(path string) (string, error) {
	b, err := ReadPrivate(path, 4096)
	if err != nil {
		return "", err
	}
	return oneLine(path, b)
}

// LoadOrCreateInstallationID returns the id stored at path, creating a random
// one the first time. It is 32 lowercase hex characters.
func LoadOrCreateInstallationID(path string) (string, error) {
	read := func() (string, error) {
		b, err := ReadPrivate(path, 64)
		if err != nil {
			return "", err
		}
		id, err := oneLine(path, b)
		if err != nil {
			return "", err
		}
		if raw, err := hex.DecodeString(id); err != nil || len(raw) != 16 || strings.ToLower(id) != id {
			return "", fmt.Errorf("%s: %w: not an installation id", path, ErrMalformed)
		}
		return id, nil
	}
	id, err := read()
	if !errors.Is(err, fs.ErrNotExist) {
		return id, err
	}
	if err := ensureDir(filepath.Dir(path)); err != nil {
		return "", err
	}
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	id = hex.EncodeToString(raw)
	if err := createPrivate(path, []byte(id+"\n")); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return read()
		}
		return "", err
	}
	return id, nil
}
