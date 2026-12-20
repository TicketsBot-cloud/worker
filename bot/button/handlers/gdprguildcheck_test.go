package handlers

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/TicketsBot-cloud/gdl/objects/guild"
	"github.com/TicketsBot-cloud/gdl/rest"
	"github.com/TicketsBot-cloud/gdl/rest/ratelimit"
	"github.com/TicketsBot-cloud/gdl/rest/request"
	"github.com/TicketsBot-cloud/worker"
	"github.com/TicketsBot-cloud/worker/bot/tokens"
	"github.com/TicketsBot-cloud/worker/bot/utils"
	"github.com/stretchr/testify/require"
)

func TestCheckOwnedGuilds(t *testing.T) {
	owners := map[uint64]uint64{1: 7, 2: 8, 4: 7}
	var fetches atomic.Int32

	fetchGuild = func(_ context.Context, _ string, _ *ratelimit.Ratelimiter, guildId uint64) (guild.Guild, error) {
		fetches.Add(1)
		switch guildId {
		case 3:
			return guild.Guild{}, request.RestError{StatusCode: http.StatusForbidden}
		case 5:
			return guild.Guild{}, errors.New("timeout")
		}
		return guild.Guild{Id: guildId, Name: fmt.Sprintf("g%d", guildId), OwnerId: owners[guildId]}, nil
	}
	t.Cleanup(func() { fetchGuild = rest.GetGuild })
	workerForGuild = func(_ context.Context, w *worker.Context, _ uint64) (*worker.Context, error) { return w, nil }
	t.Cleanup(func() { workerForGuild = utils.WorkerForGuild })

	ctx, w, cachedOwned := context.Background(), &worker.Context{}, []uint64{1, 2, 3, 4, 5}

	names, notOwned, unreachable, err := checkOwnedGuilds(ctx, w, 7, []uint64{4, 9, 1}, cachedOwned)
	require.NoError(t, err)
	require.Nil(t, names)
	require.Equal(t, []uint64{9}, notOwned)
	require.Nil(t, unreachable)
	require.Zero(t, fetches.Load())

	names, notOwned, unreachable, err = checkOwnedGuilds(ctx, w, 7, []uint64{4, 3, 2, 1}, cachedOwned)
	require.NoError(t, err)
	require.Equal(t, map[uint64]string{4: "g4", 1: "g1"}, names)
	require.Equal(t, []uint64{2}, notOwned)
	require.Equal(t, []uint64{3}, unreachable)

	_, _, _, err = checkOwnedGuilds(ctx, w, 7, []uint64{1, 5}, cachedOwned)
	require.EqualError(t, err, "timeout")

	// Server 1 only has a whitelabel bot and server 4 only the public bot.
	workerForGuild = func(_ context.Context, main *worker.Context, guildId uint64) (*worker.Context, error) {
		if guildId == 1 {
			return &worker.Context{Token: "whitelabel"}, nil
		}
		return main, nil
	}
	fetchGuild = func(_ context.Context, token string, _ *ratelimit.Ratelimiter, guildId uint64) (guild.Guild, error) {
		if (guildId == 1) != (token == "whitelabel") {
			return guild.Guild{}, request.RestError{StatusCode: http.StatusForbidden}
		}
		return guild.Guild{Id: guildId, Name: fmt.Sprintf("g%d", guildId), OwnerId: 7}, nil
	}

	names, notOwned, unreachable, err = checkOwnedGuilds(ctx, w, 7, []uint64{1, 4}, cachedOwned)
	require.NoError(t, err)
	require.Equal(t, map[uint64]string{1: "g1", 4: "g4"}, names)
	require.Nil(t, notOwned)
	require.Nil(t, unreachable)
}

func TestFetchOwnedGuild(t *testing.T) {
	public, whitelabel := &worker.Context{Token: "public"}, &worker.Context{Token: "whitelabel"}
	dm := &worker.Context{Token: "dm", IsWhitelabel: true}
	lookupErr, publicErr := errors.New("lookup failed"), errors.New("no public token")
	outage, forbidden := request.RestError{StatusCode: http.StatusInternalServerError}, request.RestError{StatusCode: http.StatusForbidden}

	tests := []struct {
		name        string
		w           *worker.Context // The bot the user is talking to, the public bot when nil
		guildWorker *worker.Context // The server's own bot, the public bot when nil
		lookupErr   error
		publicErr   error
		status      map[string]int // Keyed by token
		wantErr     error
		wantFetches []string
	}{
		{name: "no whitelabel bot", status: map[string]int{"public": 200}, wantFetches: []string{"public"}},
		{name: "missing public bot is asked once", status: map[string]int{"public": 403}, wantErr: forbidden, wantFetches: []string{"public"}},
		{name: "public bot behind another context is asked once", guildWorker: &worker.Context{Token: "public"}, status: map[string]int{"public": 403}, wantErr: forbidden, wantFetches: []string{"public"}},
		{name: "whitelabel-only server", guildWorker: whitelabel, status: map[string]int{"whitelabel": 200, "public": 403}, wantFetches: []string{"whitelabel"}},
		{name: "stale whitelabel row", guildWorker: whitelabel, status: map[string]int{"whitelabel": 403, "public": 200}, wantFetches: []string{"whitelabel", "public"}},
		{name: "revoked whitelabel token", guildWorker: whitelabel, status: map[string]int{"whitelabel": 401, "public": 200}, wantFetches: []string{"whitelabel", "public"}},
		{name: "revoked whitelabel token and no public bot", guildWorker: whitelabel, status: map[string]int{"whitelabel": 401, "public": 403}, wantErr: forbidden, wantFetches: []string{"whitelabel", "public"}},
		{name: "neither bot in server", guildWorker: whitelabel, status: map[string]int{"whitelabel": 404, "public": 403}, wantErr: forbidden, wantFetches: []string{"whitelabel", "public"}},
		{name: "whitelabel outage falls back", guildWorker: whitelabel, status: map[string]int{"whitelabel": 500, "public": 200}, wantFetches: []string{"whitelabel", "public"}},
		{name: "whitelabel outage is not blamed on the bot", guildWorker: whitelabel, status: map[string]int{"whitelabel": 500, "public": 403}, wantErr: outage, wantFetches: []string{"whitelabel", "public"}},
		{name: "lookup failure falls back", lookupErr: lookupErr, status: map[string]int{"public": 200}, wantFetches: []string{"public"}},
		{name: "lookup failure is not blamed on the bot", lookupErr: lookupErr, status: map[string]int{"public": 403}, wantErr: lookupErr, wantFetches: []string{"public"}},
		{name: "whitelabel DM about a public bot server", w: dm, status: map[string]int{"public": 200, "dm": 403}, wantFetches: []string{"public"}},
		{name: "whitelabel DM about its own server", w: dm, guildWorker: &worker.Context{Token: "dm"}, status: map[string]int{"dm": 200, "public": 403}, wantFetches: []string{"dm"}},
		{name: "whitelabel DM with a stale row asks the bot the user is talking to", w: dm, guildWorker: whitelabel, status: map[string]int{"whitelabel": 403, "dm": 200, "public": 200}, wantFetches: []string{"whitelabel", "dm"}},
		{name: "whitelabel DM where only the public bot sees the server", w: dm, guildWorker: whitelabel, status: map[string]int{"whitelabel": 403, "dm": 403, "public": 200}, wantFetches: []string{"whitelabel", "dm", "public"}},
		{name: "whitelabel DM bot in a server without its row", w: dm, status: map[string]int{"public": 403, "dm": 200}, wantFetches: []string{"public", "dm"}},
		{name: "whitelabel DM where no bot sees the server", w: dm, guildWorker: whitelabel, status: map[string]int{"whitelabel": 404, "dm": 403, "public": 403}, wantErr: forbidden, wantFetches: []string{"whitelabel", "dm", "public"}},
		{name: "whitelabel DM without the public token", w: dm, publicErr: publicErr, wantErr: publicErr},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := cmp.Or(tt.w, public)

			var fetches []string
			fetchGuild = func(_ context.Context, token string, _ *ratelimit.Ratelimiter, guildId uint64) (guild.Guild, error) {
				require.Equal(t, uint64(2), guildId)
				fetches = append(fetches, token)
				if status := tt.status[token]; status != http.StatusOK {
					return guild.Guild{}, request.RestError{StatusCode: status}
				}
				return guild.Guild{Id: guildId, OwnerId: 7}, nil
			}
			workerForGuild = func(_ context.Context, main *worker.Context, guildId uint64) (*worker.Context, error) {
				require.Equal(t, uint64(2), guildId)
				require.Equal(t, "public", main.Token)
				if tt.lookupErr != nil {
					return nil, tt.lookupErr
				}
				return cmp.Or(tt.guildWorker, main), nil
			}
			if w.IsWhitelabel {
				publicWorker = func(context.Context, *worker.Context) (*worker.Context, error) {
					if tt.publicErr != nil {
						return nil, tt.publicErr
					}
					return public, nil
				}
			}
			t.Cleanup(func() {
				fetchGuild, workerForGuild, publicWorker = rest.GetGuild, utils.WorkerForGuild, publicBotWorker
			})

			g, err := fetchOwnedGuild(context.Background(), w, 2)
			if tt.wantErr != nil {
				require.Equal(t, tt.wantErr, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, uint64(7), g.OwnerId)
			}
			require.True(t, slices.Equal(tt.wantFetches, fetches), "fetches %v, want %v", fetches, tt.wantFetches)
		})
	}
}

func TestPublicBotWorker(t *testing.T) {
	ctx, public, dm := context.Background(), &worker.Context{Token: "public"}, &worker.Context{Token: "dm", IsWhitelabel: true}

	got, err := publicBotWorker(ctx, public)
	require.NoError(t, err)
	require.Same(t, public, got)

	tokens.SetDefault(nil)
	_, err = publicBotWorker(ctx, dm)
	require.ErrorIs(t, err, tokens.ErrNotConfigured)

	tokens.SetDefault(tokens.NewResolver("main-token", nil, 0))
	t.Cleanup(func() { tokens.SetDefault(nil) })

	got, err = publicBotWorker(ctx, dm)
	require.NoError(t, err)
	require.Equal(t, "main-token", got.Token)
	require.False(t, got.IsWhitelabel)
}
