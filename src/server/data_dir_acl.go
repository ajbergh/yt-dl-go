package main

import (
	"errors"
	"strings"
)

const (
	sidLocalSystem            = "S-1-5-18"
	sidBuiltinAdministrators  = "S-1-5-32-544"
	sidOwnerRights            = "S-1-3-4"
	accessMaskGenericAll      = 0x10000000
	accessMaskGenericRead     = 0x80000000
	accessMaskGenericWrite    = 0x40000000
	accessMaskGenericExecute  = 0x20000000
	accessMaskDelete          = 0x00010000
	fileGenericReadAccess     = 0x120089
	fileGenericWriteAccess    = 0x120116
	fileGenericExecuteAccess  = 0x1200a0
	fileAllSpecificAccessMask = 0x001f01ff
	// A private DATA_DIR or media authorization file must remain usable by
	// the current user (list/read/write/traverse/delete).
	privateDataRequiredAccess = fileGenericReadAccess | fileGenericWriteAccess | fileGenericExecuteAccess | accessMaskDelete
)

// dataDirACEGrant is a single explicit DACL access rule. Deny rules are
// retained so they can subtract from the current user's effective access.
type dataDirACEGrant struct {
	SID            string
	Mask           uint32
	InheritOnly    bool
	ObjectSpecific bool
	Deny           bool
}

func expandAccessMask(mask uint32) uint32 {
	if mask&accessMaskGenericAll != 0 {
		return mask | fileAllSpecificAccessMask
	}
	if mask&accessMaskGenericRead != 0 {
		mask |= fileGenericReadAccess
	}
	if mask&accessMaskGenericWrite != 0 {
		mask |= fileGenericWriteAccess
	}
	if mask&accessMaskGenericExecute != 0 {
		mask |= fileGenericExecuteAccess
	}
	return mask
}

func privateDataDirAllowedSID(sid, currentUserSID string) bool {
	return strings.EqualFold(sid, sidLocalSystem) ||
		strings.EqualFold(sid, sidBuiltinAdministrators) ||
		strings.EqualFold(sid, sidOwnerRights) ||
		(currentUserSID != "" && strings.EqualFold(sid, currentUserSID))
}

func validatePrivateDataDirACLEntries(ownerSID, currentUserSID string, daclPresent bool, grants []dataDirACEGrant, allowSIDs, denySIDs []string) error {
	if !daclPresent {
		return errors.New("directory has a missing or permissive DACL")
	}
	if ownerSID == "" || currentUserSID == "" || !strings.EqualFold(ownerSID, currentUserSID) {
		return errors.New("directory owner is not the current user")
	}
	allowApplicable := make(map[string]struct{}, len(allowSIDs)+2)
	for _, sid := range allowSIDs {
		if sid != "" {
			allowApplicable[strings.ToUpper(sid)] = struct{}{}
		}
	}
	allowApplicable[strings.ToUpper(currentUserSID)] = struct{}{}
	// OWNER RIGHTS applies to the verified owner (the current user).
	allowApplicable[strings.ToUpper(sidOwnerRights)] = struct{}{}
	denyApplicable := make(map[string]struct{}, len(denySIDs)+2)
	for _, sid := range denySIDs {
		if sid != "" {
			denyApplicable[strings.ToUpper(sid)] = struct{}{}
		}
	}
	denyApplicable[strings.ToUpper(currentUserSID)] = struct{}{}
	denyApplicable[strings.ToUpper(sidOwnerRights)] = struct{}{}

	var allowed, denied uint32
	for _, grant := range grants {
		sid := strings.ToUpper(grant.SID)
		if !grant.Deny && !privateDataDirAllowedSID(grant.SID, currentUserSID) {
			return errors.New("directory grants access to a disallowed Windows user or group")
		}
		if grant.InheritOnly || grant.ObjectSpecific {
			continue
		}
		if grant.Deny {
			if _, ok := denyApplicable[sid]; !ok {
				continue
			}
			denied |= expandAccessMask(grant.Mask)
			continue
		}
		if _, ok := allowApplicable[sid]; !ok {
			continue
		}
		allowed |= expandAccessMask(grant.Mask)
	}
	effective := allowed &^ denied
	if effective&privateDataRequiredAccess != privateDataRequiredAccess {
		return errors.New("current user does not have required access to directory")
	}
	return nil
}

func validatePrivateDataDirACL(ownerSID, currentUserSID string, daclPresent bool, allowedSIDs []string) error {
	grants := make([]dataDirACEGrant, 0, len(allowedSIDs))
	for _, sid := range allowedSIDs {
		grants = append(grants, dataDirACEGrant{SID: sid, Mask: accessMaskGenericAll})
	}
	return validatePrivateDataDirACLEntries(ownerSID, currentUserSID, daclPresent, grants, []string{currentUserSID}, []string{currentUserSID})
}
