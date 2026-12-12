// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause
//go:build ts_android_multi_profile

package libtailscale

import (
	"fmt"
	"tailscale.com/ipn"
	"tailscale.com/tailcfg"
	"testing"
	"time"
)

type scopedStorageFixture struct {
	ShareFileHelper
	directory string
}

func (f scopedStorageFixture) FolderAvailable() bool { return true }
func (f scopedStorageFixture) ForProfile(dir string) (ShareFileHelper, error) {
	return scopedStorageFixture{directory: dir}, nil
}
func (f scopedStorageFixture) ListFilesJSON(string) (string, error) {
	return fmt.Sprintf("[%q]", f.directory), nil
}
func TestTaildropStorageFollowsProfileAcrossRoles(t *testing.T) {
	profileFileHelpers.Store(nil)
	t.Cleanup(func() { profileFileHelpers.Store(nil) })
	homeProfile := (&ipn.LoginProfile{ID: "home", Created: time.Unix(100, 0)}).View()
	workProfile := (&ipn.LoginProfile{ID: "work", Created: time.Unix(200, 0)}).View()
	home, work := &scopedProfileFileOps{profile: homeProfile}, &scopedProfileFileOps{profile: workProfile}
	if _, err := home.ListFiles(); err == nil {
		t.Fatal("accepted missing platform storage")
	}
	SetProfileShareFileHelpers(scopedStorageFixture{})
	// The same manager keeps its directory even after another account becomes
	// primary; an adapter created before storage was available also recovers.
	for _, c := range []struct {
		ops  *scopedProfileFileOps
		want string
	}{{home, taildropProfileDir(homeProfile)}, {work, taildropProfileDir(workProfile)}, {home, taildropProfileDir(homeProfile)}} {
		got, err := c.ops.ListFiles()
		if err != nil || len(got) != 1 || got[0] != c.want {
			t.Fatalf("storage: %v %v", got, err)
		}
	}
}

func TestTaildropDirectoryDoesNotReuseDeletedLogin(t *testing.T) {
	old := (&ipn.LoginProfile{ID: "abcd", Created: time.Unix(100, 0)}).View()
	newLogin := (&ipn.LoginProfile{ID: "abcd", Created: time.Unix(200, 0)}).View()
	if taildropProfileDir(old) == taildropProfileDir(newLogin) {
		t.Fatal("new login adopted deleted login storage")
	}
	legacy := (&ipn.LoginProfile{ID: "abcd", NodeID: tailcfg.StableNodeID("old-node"), ControlURL: "https://control.example"}).View()
	replacement := (&ipn.LoginProfile{ID: "abcd", NodeID: tailcfg.StableNodeID("new-node"), ControlURL: "https://control.example"}).View()
	if taildropProfileDir(legacy) == taildropProfileDir(replacement) {
		t.Fatal("legacy identity discriminator ignored")
	}
	if taildropProfileDir(old) == taildropDirName(old.ID()) || taildropProfileDir(legacy) == taildropDirName(legacy.ID()) {
		t.Fatal("unowned legacy folder adopted")
	}
	renamed := old.AsStruct()
	renamed.UserProfile.LoginName = "renamed@example.test"
	if taildropProfileDir(old) != taildropProfileDir(renamed.View()) {
		t.Fatal("renaming a login changed its storage")
	}
}
