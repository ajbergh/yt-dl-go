//go:build windows

package main

import (
	"fmt"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	accessAllowedACEType               = 0
	accessDeniedACEType                = 1
	accessAllowedCompoundACEType       = 4
	accessAllowedObjectACEType         = 5
	accessDeniedObjectACEType          = 6
	accessAllowedCallbackACEType       = 9
	accessDeniedCallbackACEType        = 10
	accessAllowedCallbackObjectACEType = 11
	accessDeniedCallbackObjectACEType  = 12
	objectTypePresent                  = 0x1
	inheritedObjectTypePresent         = 0x2
)

func isDenyACEType(aceType uint8) bool {
	return aceType == accessDeniedACEType ||
		aceType == accessDeniedObjectACEType ||
		aceType == accessDeniedCallbackACEType ||
		aceType == accessDeniedCallbackObjectACEType
}

func isObjectACEType(aceType uint8) bool {
	return aceType == accessAllowedObjectACEType ||
		aceType == accessDeniedObjectACEType ||
		aceType == accessAllowedCallbackObjectACEType ||
		aceType == accessDeniedCallbackObjectACEType
}

type currentTokenAccess struct {
	userSID   string
	allowSIDs []string
	denySIDs  []string
}

var currentTokenAccessCache struct {
	mu     sync.Mutex
	cached *currentTokenAccess
}

func currentUserTokenAccess() (*currentTokenAccess, error) {
	currentTokenAccessCache.mu.Lock()
	defer currentTokenAccessCache.mu.Unlock()
	if currentTokenAccessCache.cached != nil {
		return currentTokenAccessCache.cached, nil
	}
	token := windows.GetCurrentProcessToken()
	tokenUser, err := token.GetTokenUser()
	if err != nil {
		return nil, fmt.Errorf("read current Windows user SID: %w", err)
	}
	if tokenUser == nil || tokenUser.User.Sid == nil {
		return nil, fmt.Errorf("current Windows user SID is unavailable")
	}
	userSID := tokenUser.User.Sid.String()
	access := &currentTokenAccess{
		userSID:   userSID,
		allowSIDs: []string{userSID},
		denySIDs:  []string{userSID},
	}
	tokenGroups, err := token.GetTokenGroups()
	if err != nil {
		return nil, fmt.Errorf("read current Windows user groups: %w", err)
	}
	if tokenGroups != nil {
		groupAllow, groupDeny := classifyTokenGroupSIDs(tokenGroups.AllGroups())
		access.allowSIDs = append(access.allowSIDs, groupAllow...)
		access.denySIDs = append(access.denySIDs, groupDeny...)
	}
	currentTokenAccessCache.cached = access
	return access, nil
}

func classifyTokenGroupSIDs(groups []windows.SIDAndAttributes) (allowSIDs, denySIDs []string) {
	for _, group := range groups {
		if group.Sid == nil {
			continue
		}
		sid := group.Sid.String()
		if group.Attributes&windows.SE_GROUP_USE_FOR_DENY_ONLY != 0 {
			denySIDs = append(denySIDs, sid)
			continue
		}
		if group.Attributes&windows.SE_GROUP_ENABLED != 0 {
			allowSIDs = append(allowSIDs, sid)
			denySIDs = append(denySIDs, sid)
		}
	}
	return allowSIDs, denySIDs
}

func checkPrivateDataDirACL(path string) error {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("read directory security descriptor: %w", err)
	}
	if sd == nil {
		return fmt.Errorf("directory has no security descriptor")
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return fmt.Errorf("read directory owner: %w", err)
	}
	if owner == nil {
		return fmt.Errorf("directory has no owner")
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil { // A missing or null DACL allows unrestricted access.
		return fmt.Errorf("directory has a missing or permissive DACL")
	}
	access, err := currentUserTokenAccess()
	if err != nil {
		return err
	}

	var grants []dataDirACEGrant
	for i := uint16(0); i < dacl.AceCount; i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, uint32(i), &ace); err != nil {
			return fmt.Errorf("read directory ACL entry: %w", err)
		}
		if ace == nil {
			continue
		}
		aceType := ace.Header.AceType
		if ace.Header.AceSize < 8 || (isObjectACEType(aceType) && ace.Header.AceSize < 12) {
			return fmt.Errorf("directory ACL contains a malformed access rule")
		}
		sidOffset, recognized, objectSpecific := aceSIDOffset(ace)
		if !recognized {
			continue
		}
		if uint32(sidOffset)+8 > uint32(ace.Header.AceSize) {
			return fmt.Errorf("directory ACL contains a malformed access rule")
		}
		sid := (*windows.SID)(unsafe.Add(unsafe.Pointer(ace), sidOffset))
		sidLength := uint32(8) + uint32(*(*uint8)(unsafe.Add(unsafe.Pointer(sid), 1)))*4
		if uint32(sidOffset)+sidLength > uint32(ace.Header.AceSize) {
			return fmt.Errorf("directory ACL contains a malformed access rule")
		}
		grants = append(grants, dataDirACEGrant{
			SID:            sid.String(),
			Mask:           uint32(ace.Mask),
			InheritOnly:    ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0,
			ObjectSpecific: objectSpecific,
			Deny:           isDenyACEType(aceType),
		})
	}
	return validatePrivateDataDirACLEntries(owner.String(), access.userSID, true, grants, access.allowSIDs, access.denySIDs)
}

func aceSIDOffset(ace *windows.ACCESS_ALLOWED_ACE) (offset uintptr, recognized, objectSpecific bool) {
	switch ace.Header.AceType {
	case accessAllowedACEType, accessDeniedACEType, accessAllowedCallbackACEType, accessDeniedCallbackACEType:
		return unsafe.Offsetof(ace.SidStart), true, false
	case accessAllowedCompoundACEType:
		return unsafe.Offsetof(ace.SidStart) + 4, true, false
	case accessAllowedObjectACEType, accessDeniedObjectACEType, accessAllowedCallbackObjectACEType, accessDeniedCallbackObjectACEType:
		flags := *(*uint32)(unsafe.Add(unsafe.Pointer(ace), unsafe.Offsetof(ace.SidStart)))
		offset := unsafe.Offsetof(ace.SidStart) + unsafe.Sizeof(uint32(0))
		objectSpecific := flags&objectTypePresent != 0
		if objectSpecific {
			offset += 16
		}
		if flags&inheritedObjectTypePresent != 0 {
			offset += 16
		}
		return offset, true, objectSpecific
	default:
		return 0, false, false
	}
}
