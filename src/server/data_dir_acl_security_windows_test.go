//go:build windows

package main

import (
	"errors"
	"os"
	"testing"

	"golang.org/x/sys/windows"
)

func currentTestUserSID(t testing.TB) *windows.SID {
	t.Helper()
	tokenUser, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil || tokenUser == nil || tokenUser.User.Sid == nil {
		t.Fatalf("read current user SID: %v", err)
	}
	return tokenUser.User.Sid
}

func testFullAccessEntry(sid *windows.SID) windows.EXPLICIT_ACCESS {
	return windows.EXPLICIT_ACCESS{
		AccessPermissions: windows.ACCESS_MASK(windows.GENERIC_ALL),
		AccessMode:        windows.GRANT_ACCESS,
		Inheritance:       windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  windows.TRUSTEE_IS_GROUP,
			TrusteeValue: windows.TrusteeValueFromSID(sid),
		},
	}
}

func setTestDACL(t testing.TB, path string, owner *windows.SID, entries []windows.EXPLICIT_ACCESS) {
	t.Helper()
	acl, err := windows.ACLFromEntries(entries, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, owner, nil, acl, nil); err != nil {
		t.Fatal(err)
	}
}

func grantTestSIDAccess(t testing.TB, path string, sid *windows.SID, mask windows.ACCESS_MASK) {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	entry := windows.EXPLICIT_ACCESS{
		AccessPermissions: mask,
		AccessMode:        windows.GRANT_ACCESS,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  windows.TRUSTEE_IS_USER,
			TrusteeValue: windows.TrusteeValueFromSID(sid),
		},
	}
	merged, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{entry}, dacl)
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION, nil, nil, merged, nil); err != nil {
		t.Fatal(err)
	}
}

func TestCheckPrivateDataDirACLCurrentUserOnlyAccepted(t *testing.T) {
	root, err := os.MkdirTemp("", "yt-dl-go-current-user-acl-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	owner := currentTestUserSID(t)
	setTestDACL(t, root, owner, []windows.EXPLICIT_ACCESS{testFullAccessEntry(owner)})
	if err := checkPrivateDataDirACL(root); err != nil {
		t.Fatalf("current-user-only directory ACL rejected: %v", err)
	}
}

func TestCheckPrivateDataDirACLRejectsForeignUserGrant(t *testing.T) {
	root, err := os.MkdirTemp("", "yt-dl-go-foreign-user-acl-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	prepareTestDataDir(t, root)
	foreign := mustTestSID(t, "S-1-5-21-1111111111-2222222222-3333333333-1001")
	grantTestSIDAccess(t, root, foreign, windows.FILE_READ_DATA)
	if err := checkPrivateDataDirACL(root); err == nil {
		t.Fatal("DATA_DIR ACL with a foreign user grant was accepted")
	}
}

func TestCheckPrivateDataDirACLRejectsInsufficientCurrentUserAccess(t *testing.T) {
	root, err := os.MkdirTemp("", "yt-dl-go-readonly-acl-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	owner := currentTestUserSID(t)
	entry := testFullAccessEntry(owner)
	entry.AccessPermissions = windows.ACCESS_MASK(windows.FILE_GENERIC_READ)
	setTestDACL(t, root, owner, []windows.EXPLICIT_ACCESS{entry})
	if err := checkPrivateDataDirACL(root); err == nil {
		t.Fatal("DATA_DIR ACL without required current user access was accepted")
	}
}

func TestPrivateMediaAuthFileACLRejectsForeignUserGrant(t *testing.T) {
	path := writeTestGrant(t, "", "dGVzdA")
	owner := currentTestUserSID(t)
	setTestDACL(t, string(path), owner, []windows.EXPLICIT_ACCESS{testFullAccessEntry(owner)})
	if _, err := path.read(); err != nil {
		t.Fatalf("current-user-only media authorization file rejected: %v", err)
	}
	if cachedMediaAuthEntry(path) == nil {
		t.Fatal("validated media authorization file was not cached")
	}
	foreign := mustTestSID(t, "S-1-5-21-1111111111-2222222222-3333333333-1001")
	grantTestSIDAccess(t, string(path), foreign, windows.FILE_READ_DATA)
	// The ACL changed without changing FileInfo metadata; the cache hit must
	// still revalidate the Windows security descriptor.
	if grant := path.lookup(grantVideo, "android"); grant != nil {
		t.Fatal("media authorization file with a foreign user grant was accepted from cache")
	}
	if cachedMediaAuthEntry(path) != nil {
		t.Fatal("media authorization file with an unsafe ACL remained cached")
	}
	if _, err := path.read(); err == nil || !errors.Is(err, errMediaAuthFile) {
		t.Fatalf("media authorization file with a foreign user grant returned %v", err)
	}
}

func TestClassifyTokenGroupSIDs(t *testing.T) {
	enabled := mustTestSID(t, "S-1-5-32-545")
	denyOnly := mustTestSID(t, "S-1-5-32-544")
	disabled := mustTestSID(t, "S-1-5-32-546")
	allow, deny := classifyTokenGroupSIDs([]windows.SIDAndAttributes{
		{Sid: enabled, Attributes: windows.SE_GROUP_ENABLED},
		{Sid: denyOnly, Attributes: windows.SE_GROUP_USE_FOR_DENY_ONLY},
		{Sid: disabled, Attributes: 0},
	})
	if len(allow) != 1 || allow[0] != enabled.String() {
		t.Fatalf("allow SIDs = %v, want only enabled group", allow)
	}
	if len(deny) != 2 || deny[0] != enabled.String() || deny[1] != denyOnly.String() {
		t.Fatalf("deny SIDs = %v, want enabled and deny-only groups", deny)
	}
}
