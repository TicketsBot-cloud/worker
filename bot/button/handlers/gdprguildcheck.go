package handlers

import (
	"context"
	"errors"
	"net/http"
	"strings"

	commonutils "github.com/TicketsBot-cloud/common/utils"
	"github.com/TicketsBot-cloud/gdl/objects/guild"
	"github.com/TicketsBot-cloud/gdl/rest"
	"github.com/TicketsBot-cloud/gdl/rest/request"
	"github.com/TicketsBot-cloud/worker"
	cmdcontext "github.com/TicketsBot-cloud/worker/bot/command/context"
	"github.com/TicketsBot-cloud/worker/bot/customisation"
	"github.com/TicketsBot-cloud/worker/bot/tokens"
	"github.com/TicketsBot-cloud/worker/bot/utils"
	"github.com/TicketsBot-cloud/worker/config"
	"github.com/TicketsBot-cloud/worker/i18n"
)

var (
	fetchGuild     = rest.GetGuild
	workerForGuild = utils.WorkerForGuild
	publicWorker   = publicBotWorker
)

// /gdpr also runs in whitelabel bots' DMs, where the bot the user is talking to isn't the public bot.
func publicBotWorker(ctx context.Context, w *worker.Context) (*worker.Context, error) {
	if !w.IsWhitelabel {
		return w, nil
	}

	token, err := tokens.Resolve(ctx, config.Conf.Discord.PublicBotId, false)
	if err != nil {
		return nil, err
	}

	return &worker.Context{Token: token, BotId: config.Conf.Discord.PublicBotId, Cache: w.Cache}, nil
}

func cantSeeGuild(err error) bool {
	var restErr request.RestError
	return errors.As(err, &restErr) &&
		(restErr.StatusCode == http.StatusUnauthorized || restErr.StatusCode == http.StatusForbidden || restErr.StatusCode == http.StatusNotFound)
}

// Any bot that can see the server can say who owns it. The server's own bot goes first, since the server may
// only have a whitelabel bot.
func fetchOwnedGuild(ctx context.Context, w *worker.Context, guildId uint64) (guild.Guild, error) {
	public, err := publicWorker(ctx, w)
	if err != nil {
		return guild.Guild{}, err
	}

	var bots []*worker.Context
	guildWorker, otherErr := workerForGuild(ctx, public, guildId)
	if otherErr == nil {
		bots = append(bots, guildWorker)
	}
	bots = append(bots, w, public)

	var g guild.Guild
	asked := make(map[string]bool, len(bots))
	for _, bot := range bots {
		if asked[bot.Token] {
			continue
		}
		asked[bot.Token] = true

		if g, err = fetchGuild(ctx, bot.Token, bot.RateLimiter, guildId); err == nil {
			return g, nil
		}
		if !cantSeeGuild(err) && otherErr == nil {
			otherErr = err
		}
	}

	// A bot we couldn't use may still be in the server, so "add the bot back" would mislead.
	if otherErr != nil && cantSeeGuild(err) {
		return g, otherErr
	}
	return g, err
}

// Not Worker.GetGuild, whose cached row outlives the bot leaving. Servers the cache doesn't list as
// owned are rejected unfetched, so typed IDs can't spend the rate limit or reveal other servers' names.
func checkOwnedGuilds(ctx context.Context, w *worker.Context, userId uint64, guildIds, cachedOwned []uint64) (guildNames map[uint64]string, notOwned, unreachable []uint64, err error) {
	if notOwned := notIn(guildIds, cachedOwned); len(notOwned) > 0 {
		return nil, notOwned, nil, nil
	}

	owned, notOwned, unreachable, err := commonutils.SplitOwnedGuilds(ctx, userId, guildIds, func(ctx context.Context, guildId uint64) (guild.Guild, error) {
		return fetchOwnedGuild(ctx, w, guildId)
	})
	if err != nil {
		return nil, nil, nil, err
	}

	guildNames = make(map[uint64]string, len(owned))
	for _, g := range owned {
		guildNames[g.Id] = g.Name
	}

	return guildNames, notOwned, unreachable, nil
}

func requireOwnedGuilds(ctx *cmdcontext.ModalContext, locale *i18n.Locale, guildIds []uint64) (map[uint64]string, bool) {
	cachedOwned, err := ctx.Worker().Cache.GetGuildIdsByOwner(ctx, ctx.UserId())
	if err != nil {
		ctx.HandleError(err)
		return nil, false
	}

	guildNames, notOwned, unreachable, err := checkOwnedGuilds(ctx, ctx.Worker(), ctx.UserId(), guildIds, cachedOwned)

	switch {
	case err != nil:
		ctx.HandleError(err)
	case len(unreachable) > 0:
		ctx.ReplyRaw(customisation.Red, "Error", i18n.GetMessage(locale, i18n.GdprErrorBotNotInServer, strings.Join(guildDisplays(unreachable, nil), "\n* ")))
	case len(notOwned) > 0:
		ctx.ReplyRaw(customisation.Red, "Error", i18n.GetMessage(locale, i18n.GdprErrorNotOwnerServers, strings.Join(guildDisplays(notOwned, nil), ", ")))
	default:
		return guildNames, true
	}

	return nil, false
}
