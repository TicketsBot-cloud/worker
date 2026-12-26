package server

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	permcache "github.com/TicketsBot-cloud/common/permission"
	"github.com/TicketsBot-cloud/gdl/objects/interaction/component"
	"github.com/TicketsBot-cloud/worker/bot/button/registry"
	"github.com/TicketsBot-cloud/worker/bot/button/registry/matcher"
	"github.com/TicketsBot-cloud/worker/bot/command"
	"github.com/TicketsBot-cloud/worker/bot/command/context"
	"github.com/TicketsBot-cloud/worker/bot/customisation"
	"github.com/TicketsBot-cloud/worker/bot/dbclient"
	"github.com/TicketsBot-cloud/worker/bot/utils"
)

type AdminDebugServerEntitlementsHandler struct{}

func (h *AdminDebugServerEntitlementsHandler) Matcher() matcher.Matcher {
	return matcher.NewFuncMatcher(func(customId string) bool {
		return strings.HasPrefix(customId, "admin_debug_entitlements_")
	})
}

func (h *AdminDebugServerEntitlementsHandler) Properties() registry.Properties {
	return registry.Properties{
		Flags:           registry.SumFlags(registry.GuildAllowed, registry.CanEdit),
		Timeout:         time.Second * 10,
		PermissionLevel: permcache.Support,
		HelperOnly:      true,
	}
}

func (h *AdminDebugServerEntitlementsHandler) Execute(ctx *context.ButtonContext) {
	// Extract guild ID from custom ID
	guildId, err := strconv.ParseUint(strings.ReplaceAll(ctx.InteractionData.CustomId, "admin_debug_entitlements_", ""), 10, 64)
	if err != nil {
		ctx.HandleError(err)
		return
	}

	worker, err := utils.WorkerForGuild(ctx, ctx.Worker(), guildId)
	if err != nil {
		ctx.HandleError(err)
		return
	}

	// Get guild to fetch owner ID
	guild, err := worker.GetGuild(guildId)
	if err != nil {
		ctx.HandleError(err)
		return
	}

	// Get active entitlements
	entitlements, err := dbclient.Client.Entitlements.ListGuildSubscriptions(ctx, guildId, guild.OwnerId, 0)
	if err != nil {
		ctx.HandleError(err)
		return
	}

	if len(entitlements) == 0 {
		ctx.ReplyRaw(customisation.Orange, "No Entitlements", "No active entitlements found for this server.")
		return
	}

	// Build response for each entitlement
	var response strings.Builder
	for i, entitlement := range entitlements {
		fmt.Fprintf(&response, "### Entitlement %d\n", i+1)

		// Subscription owner
		if entitlement.UserId != nil {
			subscriptionOwnerId := strconv.FormatUint(*entitlement.UserId, 10)
			subscriptionOwner, err := ctx.Worker().GetUser(*entitlement.UserId)
			if err == nil {
				fmt.Fprintf(&response, "**Subscription Owner:** `%s` - <@%s> (%s)\n", subscriptionOwner.Username, subscriptionOwnerId, subscriptionOwnerId)
			} else {
				fmt.Fprintf(&response, "**Subscription Owner:** `Unknown` - <@%s> (%s)\n", subscriptionOwnerId, subscriptionOwnerId)
			}
		} else {
			response.WriteString("**Subscription Owner:** `None`\n")
		}

		// Expiration
		expiresAt := "Never"
		if entitlement.ExpiresAt != nil {
			expiresAt = fmt.Sprintf("<t:%d:f>, <t:%d:R>", entitlement.ExpiresAt.Unix(), entitlement.ExpiresAt.Unix())
		}
		fmt.Fprintf(&response, "**Premium Expires:** %s\n", expiresAt)

		// SKU details
		fmt.Fprintf(&response, "**SKU ID:** ||`%s`||\n", entitlement.SkuId.String())
		fmt.Fprintf(&response, "**SKU Priority:** `%d`\n", entitlement.SkuPriority)

		// Add separator between entitlements
		if i < len(entitlements)-1 {
			response.WriteString("\n")
		}
	}

	_, _ = ctx.ReplyWith(command.NewEphemeralMessageResponseWithComponents([]component.Component{
		utils.BuildAdminContainerRaw(
			ctx,
			customisation.Green,
			"Admin - Debug Server - Entitlements",
			response.String(),
		),
	}))
}
