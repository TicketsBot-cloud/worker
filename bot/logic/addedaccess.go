package logic

import (
	"context"

	"github.com/TicketsBot-cloud/common/botpermissions"
	"github.com/TicketsBot-cloud/database"
	"github.com/TicketsBot-cloud/gdl/objects/channel"
	"github.com/TicketsBot-cloud/gdl/permission"
	"github.com/TicketsBot-cloud/worker/bot/dbclient"
)

// KeepAddedAccess re-applies the users and roles that were given access to a ticket after it was opened (/add and
// "Start Ticket") to a freshly built overwrite set. Channel edits replace every overwrite, so without this they would
// lose access. current is the channel's overwrites before the edit.
func KeepAddedAccess(ctx context.Context, ticket database.Ticket, panel *database.Panel, current, rebuilt []channel.PermissionOverwrite) ([]channel.PermissionOverwrite, error) {
	members, err := dbclient.Client.TicketMembers.Get(ctx, ticket.GuildId, ticket.Id)
	if err != nil {
		return nil, err
	}

	roles := findAddedRoles(current, ticket.GuildId)
	if len(members) == 0 && len(roles) == 0 {
		return rebuilt, nil
	}

	var additionalPermissions database.TicketPermissions
	if panel != nil {
		additionalPermissions, err = dbclient.Client.PanelTicketPermissions.Get(ctx, panel.PanelId)
		if err != nil {
			return nil, err
		}
	}

	added := make([]channel.PermissionOverwrite, 0, len(members)+len(roles))
	for _, userId := range members {
		added = append(added, BuildUserOverwrite(userId, additionalPermissions))
	}

	for _, roleId := range roles {
		added = append(added, BuildRoleOverwrite(roleId, additionalPermissions))
	}

	return mergeAddedOverwrites(rebuilt, added), nil
}

// findAddedRoles returns the roles that were added to a ticket with /add. They are not stored in the database, so they
// are recognised by their overwrite: BuildRoleOverwrite always sets the same permissions to either allow or deny,
// whatever the panel's settings are, and no staff overwrite covers that exact set. Anything else is ignored, so that a
// staff role is never mistaken for an added one and let back into a claimed ticket.
func findAddedRoles(overwrites []channel.PermissionOverwrite, guildId uint64) []uint64 {
	template := BuildRoleOverwrite(0, database.TicketPermissions{})
	covered := template.Allow | template.Deny
	required := permission.BuildPermissions(botpermissions.MinimalPermissions...)

	var roles []uint64
	for _, ow := range overwrites {
		if ow.Type != channel.PermissionTypeRole || ow.Id == guildId {
			continue
		}

		if ow.Allow|ow.Deny == covered && ow.Allow&required == required {
			roles = append(roles, ow.Id)
		}
	}

	return roles
}

// mergeAddedOverwrites adds each added overwrite to the rebuilt set without creating duplicates. An existing overwrite
// that can already send messages (opener, claimer, admins) is at least as permissive, so it is kept. A read-only one is
// replaced, as the user or role was explicitly added to the ticket.
func mergeAddedOverwrites(rebuilt, added []channel.PermissionOverwrite) []channel.PermissionOverwrite {
	merged := append([]channel.PermissionOverwrite{}, rebuilt...)

outer:
	for _, ow := range added {
		for i, existing := range merged {
			if existing.Id != ow.Id || existing.Type != ow.Type {
				continue
			}

			if !permission.HasPermissionRaw(existing.Allow, permission.SendMessages) {
				merged[i] = ow
			}

			continue outer
		}

		merged = append(merged, ow)
	}

	return merged
}
