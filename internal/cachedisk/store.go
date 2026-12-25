// Package cachedisk is the host side of `up --cache` (ADR-0005). A Store
// keeps one Pool's saved cache disk (a raw ext4 image) and hands every Runner a
// private copy of it. It knows nothing about jobs: whether a copy may become
// the saved disk is the caller's decision.
//
// Layout of the Pool's directory (0700, files 0600), safe to delete while the
// Pool is stopped:
//
//	meta.json   which image is current; replaced atomically
//	v<N>.img    the current image; absent while the cache is empty
//	blank.img   an empty formatted image, so a reset needs no VM
//	format/     where blank.img is made
//	work/       per-Runner copies, wiped at start
//
// The Pool lock guarantees a single owner.
package cachedisk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// MaxAge is how long a cache may build on itself before it starts over from
// empty: old Docker images and packages would otherwise pile up for ever.
const MaxAge = 7 * 24 * time.Hour

const metaFile, blankFile = "meta.json", "blank.img"

// State is the current cache, as kept in meta.json.
type State struct {
	// Version goes up on every save and every reset, so a copy can tell
	// whether it is still based on the current one.
	Version int64 `json:"version"`
	Empty   bool  `json:"empty"` // the current image is blank.img
	Used    int64 `json:"used_bytes"`
	SizeMiB int64 `json:"size_mib"`
	// Image is the Runner image whose jobs filled this cache. Another one may
	// have other user IDs, or be a system that these toolchains do not run on.
	Image string `json:"image"`
	// Saved is zero until the first save after a reset.
	Saved time.Time `json:"saved_at"`
	// Created is when this cache started from empty.
	Created time.Time `json:"created_at"`
}

// Store is one Pool's cache.
type Store struct {
	dir string
	now func() time.Time

	// mu guards state and the image files: copies share it, a save or reset
	// has it alone.
	mu    sync.RWMutex
	state State
}

// Open prepares the cache in dir. A cache that is damaged, or was made for a
// different size or Runner image, is dropped. format must put an empty ext4 filesystem on the
// file it is given; it is called only when there is no usable blank image, and
// that file is the only thing in its directory.
func Open(ctx context.Context, dir string, sizeMiB int64, image string, now func() time.Time, format func(ctx context.Context, path string) error) (*Store, error) {
	s := &Store{dir: dir, now: now}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	for _, d := range []string{"work", "format"} {
		if err := os.RemoveAll(s.path(d)); err != nil {
			return nil, err
		}
		if err := os.Mkdir(s.path(d), 0o700); err != nil {
			return nil, err
		}
	}
	s.load()
	if s.state.SizeMiB != sizeMiB {
		os.Remove(s.path(blankFile))
	}
	blank, err := inspect(s.path(blankFile))
	if err != nil {
		if blank, err = s.makeBlank(ctx, sizeMiB, format); err != nil {
			return nil, fmt.Errorf("create an empty cache disk: %w", err)
		}
	}
	if !s.state.Empty && s.state.SizeMiB == sizeMiB && s.state.Image == image {
		if _, err := inspect(s.image()); err == nil && !s.expired() {
			s.sweep()
			return s, nil
		}
	}
	s.state.SizeMiB, s.state.Image = sizeMiB, image
	return s, s.resetTo(blank)
}

func (s *Store) path(name string) string { return filepath.Join(s.dir, name) }

// Dir is where the cache lives.
func (s *Store) Dir() string { return s.dir }

// State returns the current state.
func (s *Store) State() State {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.state
}

func (s *Store) image() string {
	if s.state.Empty {
		return s.path(blankFile)
	}
	return s.versionImage(s.state.Version)
}

func (s *Store) versionImage(v int64) string { return s.path(fmt.Sprintf("v%d.img", v)) }

// load reads meta.json. Anything unreadable is an empty cache.
func (s *Store) load() {
	s.state = State{Empty: true}
	b, err := os.ReadFile(s.path(metaFile))
	if err != nil {
		return
	}
	var st State
	if json.Unmarshal(b, &st) == nil && st.Version > 0 {
		s.state = st
	}
}

func (s *Store) makeBlank(ctx context.Context, sizeMiB int64, format func(context.Context, string) error) (Usage, error) {
	tmp := filepath.Join(s.path("format"), blankFile)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return Usage{}, err
	}
	err = f.Truncate(sizeMiB << 20)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return Usage{}, err
	}
	if err := format(ctx, tmp); err != nil {
		return Usage{}, err
	}
	u, err := inspect(tmp)
	if err != nil {
		return Usage{}, err
	}
	return u, os.Rename(tmp, s.path(blankFile))
}

// commit writes st as the current state, then drops images it replaced.
func (s *Store) commit(st State) error {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path(metaFile + ".tmp")
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.path(metaFile)); err != nil {
		return err
	}
	s.state = st
	s.sweep()
	return nil
}

// sweep removes every saved image but the current one.
func (s *Store) sweep() {
	entries, _ := os.ReadDir(s.dir)
	for _, e := range entries {
		if n := e.Name(); strings.HasPrefix(n, "v") && strings.HasSuffix(n, ".img") && s.path(n) != s.image() {
			os.Remove(s.path(n))
		}
	}
}

// resetTo starts over from the blank image. The caller has the Store alone.
func (s *Store) resetTo(blank Usage) error {
	return s.commit(State{
		Version: s.state.Version + 1, Empty: true, Used: blank.Used,
		SizeMiB: s.state.SizeMiB, Image: s.state.Image, Created: s.now(),
	})
}

func (s *Store) reset() error {
	blank, err := inspect(s.path(blankFile))
	if err != nil {
		return err
	}
	return s.resetTo(blank)
}

// Drop starts over from empty, unless version is no longer the current one or
// is empty already. It reports whether it did.
func (s *Store) Drop(version int64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.Version != version || s.state.Empty {
		return false, nil
	}
	err := s.reset()
	return err == nil, err
}

func (s *Store) expired() bool {
	return !s.state.Empty && s.now().Sub(s.state.Created) >= MaxAge
}

// Lease is one Runner's private copy.
type Lease struct {
	Path string
	Base State // what it was copied from
	Copy Copy
}

// Lease copies the current image for the Runner called name. A cache past
// MaxAge is reset first.
func (s *Store) Lease(name string) (*Lease, error) {
	s.mu.Lock()
	if s.expired() {
		if err := s.reset(); err != nil {
			s.mu.Unlock()
			return nil, fmt.Errorf("reset the expired cache: %w", err)
		}
	}
	s.mu.Unlock()

	s.mu.RLock()
	defer s.mu.RUnlock()
	l := &Lease{Path: filepath.Join(s.dir, "work", name+".img"), Base: s.state}
	var err error
	if l.Copy, err = copyImage(s.image(), l.Path); err != nil {
		return nil, fmt.Errorf("copy the cache disk: %w", err)
	}
	return l, nil
}

// Release deletes the copy. It does nothing for one that was saved.
func (l *Lease) Release() error {
	if err := os.Remove(l.Path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// Usage reads how full the copy is. It fails if the copy cannot be saved
// because its VM did not unmount it cleanly.
func (l *Lease) Usage() (Usage, error) { return inspect(l.Path) }

// Action is what Update does.
type Action int

const (
	Keep  Action = iota // leave the cache as it is
	Save                // make the copy the current image, without what was deleted from it
	Reset               // start over from empty
)

// Update asks decide what to do and does it, with nothing else touching the
// cache in between: decide sees the state the action applies to. The copy's VM
// must be gone.
func (s *Store) Update(l *Lease, u Usage, decide func(State) Action) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch decide(s.state) {
	case Reset:
		return s.reset()
	case Save:
		next := s.state
		next.Version, next.Empty, next.Used, next.Saved = s.state.Version+1, false, u.Used, s.now()
		if err := eraseFree(l.Path); err != nil {
			return err
		}
		// On disk before meta.json names it, so a power cut cannot leave the
		// cache pointing at half an image.
		if err := syncFile(l.Path); err != nil {
			return err
		}
		if err := os.Rename(l.Path, s.versionImage(next.Version)); err != nil {
			return err
		}
		if err := s.commit(next); err != nil {
			os.Remove(s.versionImage(next.Version)) // nothing names it
			return err
		}
	}
	return nil
}

func syncFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
