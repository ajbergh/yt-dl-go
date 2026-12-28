package main

import "testing"

func TestValidatePrivateDataDirACLEntriesRequiresCurrentUserAccess(t *testing.T) {
	const (
		user  = "S-1-5-21-user"
		other = "S-1-5-21-other"
	)
	full := uint32(accessMaskGenericAll)
	tests := []struct {
		name    string
		grants  []dataDirACEGrant
		wantErr bool
	}{
		{
			name:   "current user only full access",
			grants: []dataDirACEGrant{{SID: user, Mask: full}},
		},
		{
			name: "current user explicit rights",
			grants: []dataDirACEGrant{{
				SID:  user,
				Mask: privateDataRequiredAccess,
			}},
		},
		{
			name:    "current user read only",
			grants:  []dataDirACEGrant{{SID: user, Mask: 0x120089}},
			wantErr: true,
		},
		{
			name: "current user inherit only",
			grants: []dataDirACEGrant{{
				SID:         user,
				Mask:        full,
				InheritOnly: true,
			}},
			wantErr: true,
		},
		{
			name: "foreign user rejected",
			grants: []dataDirACEGrant{
				{SID: user, Mask: full},
				{SID: other, Mask: 0x1},
			},
			wantErr: true,
		},
		{
			name: "foreign user inherit only still rejected",
			grants: []dataDirACEGrant{
				{SID: user, Mask: full},
				{SID: other, Mask: 0x1, InheritOnly: true},
			},
			wantErr: true,
		},
		{
			name: "deny blocks current user access",
			grants: []dataDirACEGrant{
				{SID: user, Mask: full},
				{SID: user, Mask: 0x2, Deny: true},
			},
			wantErr: true,
		},
		{
			name: "owner rights grant counts for verified owner",
			grants: []dataDirACEGrant{
				{SID: sidOwnerRights, Mask: full},
			},
		},
		{
			name: "object-specific current user grant does not satisfy general access",
			grants: []dataDirACEGrant{
				{SID: user, Mask: full, ObjectSpecific: true},
			},
			wantErr: true,
		},
		{
			name: "object-specific foreign user grant is still rejected",
			grants: []dataDirACEGrant{
				{SID: user, Mask: full},
				{SID: other, Mask: 0x1, ObjectSpecific: true},
			},
			wantErr: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validatePrivateDataDirACLEntries(user, user, true, test.grants, []string{user}, []string{user})
			if (err != nil) != test.wantErr {
				t.Fatalf("validatePrivateDataDirACLEntries() error = %v, wantErr %v", err, test.wantErr)
			}
		})
	}
}
