// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package libtailscale

import "sync/atomic"

// ProfileShareFileHelpers creates Taildrop storage scoped to one profile.
// Experimental simultaneous-tailnet builds use it for secondary profiles, so
// their received files never share the primary's directory. Other builds
// ignore it.
type ProfileShareFileHelpers interface {
	// ForProfile returns a helper rooted at a subdirectory with the given name
	// inside the Taildrop directory, creating it when first used.
	ForProfile(directoryName string) (ShareFileHelper, error)
	// FolderAvailable reports whether the app currently holds access to the
	// Taildrop folder. Profile helpers fail promptly when it does not.
	FolderAvailable() bool
}

var profileFileHelpers atomic.Pointer[ProfileShareFileHelpers]

// SetProfileShareFileHelpers registers the app's profile-scoped storage.
func SetProfileShareFileHelpers(f ProfileShareFileHelpers) {
	profileFileHelpers.Store(&f)
}

func profileShareFileHelpers() ProfileShareFileHelpers {
	if f := profileFileHelpers.Load(); f != nil {
		return *f
	}
	return nil
}
