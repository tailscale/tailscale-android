// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause
//go:build ts_android_multi_profile

package libtailscale

import (
	"errors"
	"io"
	"os"

	"tailscale.com/ipn"
)

// Each receive manager keeps an immutable identity. Resolve the platform adapter
// only during file operations, outside backend locks; sign-in and storage grants
// can become available after the backend starts. Never fall back to the shared
// primary folder, including when a formerly secondary account becomes primary.
type scopedProfileFileOps struct{ profile ipn.LoginProfileView }

func (s *scopedProfileFileOps) load() (*androidFileOps, error) {
	factory := profileShareFileHelpers()
	if factory == nil || !s.profile.Valid() || s.profile.ID() == "" {
		return nil, errors.New("profile Taildrop storage is unavailable")
	}
	helper, err := factory.ForProfile(taildropProfileDir(s.profile))
	if err != nil {
		return nil, err
	}
	if helper == nil {
		return nil, errors.New("profile Taildrop storage is unavailable")
	}
	return newAndroidFileOps(helper), nil
}
func (s *scopedProfileFileOps) OpenWriter(n string, o int64, m os.FileMode) (io.WriteCloser, string, error) {
	f, e := s.load()
	if e != nil {
		return nil, "", e
	}
	return f.OpenWriter(n, o, m)
}
func (s *scopedProfileFileOps) OpenReader(n string) (io.ReadCloser, error) {
	f, e := s.load()
	if e != nil {
		return nil, e
	}
	return f.OpenReader(n)
}
func (s *scopedProfileFileOps) Remove(n string) error {
	f, e := s.load()
	if e != nil {
		return e
	}
	return f.Remove(n)
}
func (s *scopedProfileFileOps) Rename(p, n string) (string, error) {
	f, e := s.load()
	if e != nil {
		return "", e
	}
	return f.Rename(p, n)
}
func (s *scopedProfileFileOps) ListFiles() ([]string, error) {
	f, e := s.load()
	if e != nil {
		return nil, e
	}
	return f.ListFiles()
}
func (s *scopedProfileFileOps) Stat(n string) (os.FileInfo, error) {
	f, e := s.load()
	if e != nil {
		return nil, e
	}
	return f.Stat(n)
}
