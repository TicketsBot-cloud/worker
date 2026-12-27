package logic

import (
	"testing"

	"github.com/TicketsBot-cloud/common/botpermissions"
	"github.com/TicketsBot-cloud/database"
	"github.com/TicketsBot-cloud/gdl/objects/channel"
	"github.com/TicketsBot-cloud/gdl/permission"
	"github.com/stretchr/testify/require"
)

const (
	testGuildId  = uint64(1)
	testOpenerId = uint64(10)
	testClaimer  = uint64(11)
	testSelfId   = uint64(12)
	testSupport  = uint64(13)
	testAdmin    = uint64(14)
	testAdded    = uint64(15)
	testRole     = uint64(20)
	testStaff    = uint64(21)
)

var allTicketPermissions = database.TicketPermissions{
	AttachFiles:         true,
	EmbedLinks:          true,
	AddReactions:        true,
	SendTTSMessages:     true,
	UseExternalEmojis:   true,
	UseExternalStickers: true,
	SendVoiceMessages:   true,
}

func standardOverwrite(id uint64, overwriteType channel.PermissionOverwriteType) channel.PermissionOverwrite {
	return channel.PermissionOverwrite{
		Id:    id,
		Type:  overwriteType,
		Allow: permission.BuildPermissions(botpermissions.StandardPermissions...),
	}
}

func find(t *testing.T, overwrites []channel.PermissionOverwrite, id uint64) channel.PermissionOverwrite {
	t.Helper()

	var matches []channel.PermissionOverwrite
	for _, ow := range overwrites {
		if ow.Id == id {
			matches = append(matches, ow)
		}
	}

	require.Len(t, matches, 1, "expected exactly one overwrite for %d", id)
	return matches[0]
}

func TestFindAddedRoles(t *testing.T) {
	readOnly := channel.PermissionOverwrite{
		Id:    testStaff,
		Type:  channel.PermissionTypeRole,
		Allow: permission.BuildPermissions(readOnlyAllowed...),
		Deny:  permission.BuildPermissions(readOnlyDenied...),
	}

	removed := channel.PermissionOverwrite{
		Id:   testRole,
		Type: channel.PermissionTypeRole,
		Deny: permission.BuildPermissions(botpermissions.StandardPermissions...),
	}

	tests := []struct {
		name      string
		overwrite channel.PermissionOverwrite
		want      []uint64
	}{
		{"added, no extra permissions", BuildRoleOverwrite(testRole, database.TicketPermissions{}), []uint64{testRole}},
		{"added, some extra permissions", BuildRoleOverwrite(testRole, database.TicketPermissions{AttachFiles: true}), []uint64{testRole}},
		{"added, all extra permissions", BuildRoleOverwrite(testRole, allTicketPermissions), []uint64{testRole}},
		{"removed with /remove", removed, nil},
		{"default team or admin role", standardOverwrite(testStaff, channel.PermissionTypeRole), nil},
		{"read-only support role", readOnly, nil},
		{"custom team role, nothing allowed", BuildStaffRoleOverwrite(testStaff, database.SupportTeamPermissions{}), nil},
		{"custom team role, can type", BuildStaffRoleOverwrite(testStaff, database.SupportTeamPermissions{SendMessages: true, UseApplicationCommands: true}), nil},
		{"user", BuildUserOverwrite(testAdded, allTicketPermissions), nil},
		{"everyone", BuildRoleOverwrite(testGuildId, allTicketPermissions), nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, findAddedRoles([]channel.PermissionOverwrite{tt.overwrite}, testGuildId))
		})
	}
}

func TestMergeAddedOverwritesClaimed(t *testing.T) {
	claimer := standardOverwrite(testClaimer, channel.PermissionTypeMember)
	perms := database.TicketPermissions{AttachFiles: true}

	sets := map[string][]channel.PermissionOverwrite{
		"support can't view": overwritesCantView(claimer, testClaimer, testSelfId, testOpenerId, testGuildId, []uint64{testAdmin}, nil, nil, perms),
		"support can't type": overwritesCantType(claimer, testClaimer, testSelfId, testOpenerId, testGuildId, []uint64{testSupport}, []uint64{testStaff}, []uint64{testAdmin}, nil, nil, perms),
	}

	for name, rebuilt := range sets {
		t.Run(name, func(t *testing.T) {
			user := BuildUserOverwrite(testAdded, perms)
			role := BuildRoleOverwrite(testRole, perms)

			merged := mergeAddedOverwrites(rebuilt, []channel.PermissionOverwrite{user, role})
			require.Equal(t, append(append([]channel.PermissionOverwrite{}, rebuilt...), user, role), merged)
		})
	}
}

func TestMergeAddedOverwritesExisting(t *testing.T) {
	perms := database.TicketPermissions{}
	claimer := standardOverwrite(testClaimer, channel.PermissionTypeMember)
	rebuilt := overwritesCantType(claimer, testClaimer, testSelfId, testOpenerId, testGuildId, []uint64{testSupport}, []uint64{testStaff}, []uint64{testAdmin}, nil, nil, perms)
	original := append([]channel.PermissionOverwrite{}, rebuilt...)

	merged := mergeAddedOverwrites(rebuilt, []channel.PermissionOverwrite{
		BuildUserOverwrite(testClaimer, perms),
		BuildUserOverwrite(testAdmin, perms),
		BuildUserOverwrite(testSupport, perms),
	})

	require.Equal(t, claimer, find(t, merged, testClaimer), "claimer keeps their own overwrite")
	require.Equal(t, standardOverwrite(testAdmin, channel.PermissionTypeMember), find(t, merged, testAdmin), "admin keeps full access")
	require.Equal(t, BuildUserOverwrite(testSupport, perms), find(t, merged, testSupport), "an added support rep can type")
	require.False(t, permission.HasPermissionRaw(find(t, merged, testStaff).Allow, permission.SendMessages), "other support stays read-only")
	require.Equal(t, original, rebuilt, "input is not modified")
}
