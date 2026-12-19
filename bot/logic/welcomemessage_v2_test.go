package logic

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/TicketsBot-cloud/common/model"
	"github.com/TicketsBot-cloud/common/premium"
	"github.com/TicketsBot-cloud/database"
	"github.com/TicketsBot-cloud/gdl/objects/channel/embed"
	"github.com/TicketsBot-cloud/gdl/objects/channel/message"
	"github.com/TicketsBot-cloud/gdl/objects/interaction/component"
	"github.com/TicketsBot-cloud/gdl/objects/user"
	"github.com/TicketsBot-cloud/gdl/rest/ratelimit"
	"github.com/TicketsBot-cloud/gdl/rest/request"
	"github.com/TicketsBot-cloud/worker"
	"github.com/TicketsBot-cloud/worker/bot/command/registry"
	"github.com/TicketsBot-cloud/worker/bot/customisation"
	"github.com/TicketsBot-cloud/worker/bot/errorcontext"
	"github.com/TicketsBot-cloud/worker/bot/utils"
	"github.com/TicketsBot-cloud/worker/i18n"
	"github.com/stretchr/testify/require"
)

func strPtr(s string) *string { return &s }

func TestHasPaidPremium(t *testing.T) {
	tests := []struct {
		name   string
		tier   premium.PremiumTier
		source model.EntitlementSource
		want   bool
	}{
		{"no premium", premium.None, model.EntitlementSourceVoting, false},
		{"no premium with paid source", premium.None, model.EntitlementSourceDiscord, false},
		{"voting premium", premium.Premium, model.EntitlementSourceVoting, false},
		{"paid premium", premium.Premium, model.EntitlementSourceDiscord, true},
		{"paid whitelabel", premium.Whitelabel, model.EntitlementSourcePatreon, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, hasPaidPremium(tt.tier, tt.source))
		})
	}
}

func TestWelcomeV2Tree(t *testing.T) {
	validTree := `[{"type":10,"content":"hello"}]`

	tests := []struct {
		name      string
		panel     *database.Panel
		paid      bool
		wantLen   int
		wantError bool
	}{
		{"nil panel", nil, true, 0, false},
		{"panel not using v2", &database.Panel{WelcomeMessageComponents: strPtr(validTree)}, true, 0, false},
		{"paid with tree", &database.Panel{WelcomeMessageUsesComponentsV2: true, WelcomeMessageComponents: strPtr(validTree)}, true, 1, false},
		{"no paid premium", &database.Panel{WelcomeMessageUsesComponentsV2: true, WelcomeMessageComponents: strPtr(validTree)}, false, 0, false},
		{"null tree", &database.Panel{WelcomeMessageUsesComponentsV2: true}, true, 0, false},
		{"empty array tree", &database.Panel{WelcomeMessageUsesComponentsV2: true, WelcomeMessageComponents: strPtr("[]")}, true, 0, false},
		{"json null tree", &database.Panel{WelcomeMessageUsesComponentsV2: true, WelcomeMessageComponents: strPtr("null")}, true, 0, false},
		{"malformed tree", &database.Panel{WelcomeMessageUsesComponentsV2: true, WelcomeMessageComponents: strPtr("{")}, true, 0, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tree, err := welcomeV2Tree(tt.panel, tt.paid)
			if tt.wantError {
				require.Error(t, err)
				return
			}

			require.NoError(t, err)
			require.Len(t, tree, tt.wantLen)
		})
	}
}

func TestTransformComponentText(t *testing.T) {
	linkUrl := "https://example.com/%user%"
	small := component.ThumbnailSizeSmall
	tree := []component.Component{
		component.BuildContainer(component.Container{
			Components: []component.Component{
				component.BuildSection(component.Section{
					Components: []component.Component{
						component.BuildTextDisplay(component.TextDisplay{Content: "section %user%"}),
					},
					Accessory: component.BuildThumbnail(component.Thumbnail{Media: component.UnfurledMediaItem{Url: "%avatar_url%"}, Size: &small}),
				}),
				component.BuildActionRow(
					component.BuildButton(component.Button{Label: "Docs %user%", Style: component.ButtonStyleLink, Url: &linkUrl}),
				),
				component.BuildMediaGallery(component.MediaGallery{Items: []component.MediaGalleryItem{{Media: component.UnfurledMediaItem{Url: "%avatar_url%"}}}}),
			},
		}),
		component.BuildTextDisplay(component.TextDisplay{Content: "top %user%"}),
		component.BuildSeparator(component.Separator{}),
	}

	got := transformComponentText(tree, componentTextTransform{
		Text:  func(s string) string { return strings.ReplaceAll(s, "%user%", "TEXT") },
		Label: func(s string) string { return strings.ReplaceAll(s, "%user%", "LABEL") },
		Url:   func(s string) string { return strings.ReplaceAll(s, "%avatar_url%", "AVATAR") },
	})

	container := got[0].ComponentData.(component.Container)
	section := container.Components[0].ComponentData.(component.Section)
	require.Equal(t, "section TEXT", section.Components[0].ComponentData.(component.TextDisplay).Content)
	require.Equal(t, "AVATAR", section.Accessory.ComponentData.(component.Thumbnail).Media.Url)
	require.Equal(t, &small, section.Accessory.ComponentData.(component.Thumbnail).Size)

	button := container.Components[1].ComponentData.(component.ActionRow).Components[0].ComponentData.(component.Button)
	require.Equal(t, "Docs LABEL", button.Label)
	require.Equal(t, "https://example.com/%user%", *button.Url, "only the avatar placeholder is resolved in URLs")

	gallery := container.Components[2].ComponentData.(component.MediaGallery)
	require.Equal(t, "AVATAR", gallery.Items[0].Media.Url)

	require.Equal(t, "top TEXT", got[1].ComponentData.(component.TextDisplay).Content)
	require.Equal(t, component.ComponentSeparator, got[2].Type)

	require.Equal(t, "top %user%", tree[1].ComponentData.(component.TextDisplay).Content)
	require.Equal(t, "Docs %user%", tree[0].ComponentData.(component.Container).Components[1].ComponentData.(component.ActionRow).Components[0].ComponentData.(component.Button).Label)

	require.Nil(t, transformComponentText(nil, componentTextTransform{}))
}

func TestTransformComponentTextOverflowMenu(t *testing.T) {
	long := strings.Repeat("é", 110)
	menu := `{"type":25,"groups":[{"label":"Links","components":[` +
		`{"type":26,"style":3,"label":"Docs %user%","url":"%avatar_url%","description":"For %user%"},` +
		`{"type":26,"style":3,"label":"Site","url":"https://example.com/%user%","description":"%blank%"},` +
		`{"type":26,"style":3,"label":"` + long + `","url":"https://example.com","description":"` + long + `"}]}]}`
	button := `{"type":2,"style":5,"label":"` + long + `","url":"https://example.com"}`
	panel := &database.Panel{
		WelcomeMessageUsesComponentsV2: true,
		WelcomeMessageComponents:       strPtr(`[{"type":1,"components":[` + menu + `,` + button + `]},{"type":9,"components":[{"type":10,"content":"hi"}],"accessory":` + menu + `}]`),
	}

	tree, err := welcomeV2Tree(panel, true)
	require.NoError(t, err)

	got := transformComponentText(tree, componentTextTransform{
		Text:  identityString,
		Label: strings.NewReplacer("%user%", "LABEL", "%blank%", "").Replace,
		Url:   func(s string) string { return strings.ReplaceAll(s, "%avatar_url%", "AVATAR") },
	})

	require.Equal(t, strings.Repeat("é", buttonLabelLimit), got[0].ComponentData.(component.ActionRow).Components[1].ComponentData.(component.Button).Label)

	menus := func(tree []component.Component) []component.OverflowMenu {
		return []component.OverflowMenu{
			tree[0].ComponentData.(component.ActionRow).Components[0].ComponentData.(component.OverflowMenu),
			tree[1].ComponentData.(component.Section).Accessory.ComponentData.(component.OverflowMenu),
		}
	}

	for _, m := range menus(got) {
		require.Equal(t, "Links", *m.Groups[0].Label)
		items := m.Groups[0].Components
		require.Equal(t, "Docs LABEL", items[0].Label)
		require.Equal(t, "For LABEL", *items[0].Description)
		require.Equal(t, "AVATAR", *items[0].Url)
		require.Equal(t, "Site", items[1].Label)
		require.Nil(t, items[1].Description)
		require.Equal(t, "https://example.com/%user%", *items[1].Url, "only the avatar placeholder is resolved in URLs")
		require.Equal(t, strings.Repeat("é", buttonLabelLimit), items[2].Label)
		require.Equal(t, strings.Repeat("é", menuItemDescriptionLimit), *items[2].Description)
	}

	for _, m := range menus(tree) {
		require.Equal(t, "Docs %user%", m.Groups[0].Components[0].Label)
		require.Equal(t, "For %user%", *m.Groups[0].Components[0].Description)
		require.Equal(t, "%avatar_url%", *m.Groups[0].Components[0].Url)
	}

	require.Equal(t, []string{"hi"}, textDisplayContents(tree), "menu items don't count toward the text display budget")
}

func TestTransformComponentTextCollapsible(t *testing.T) {
	long := strings.Repeat("é", 110)
	collapsible := `{"type":24,"id":3,"items":[` +
		`{"label":"Docs %user%","description":"For %user%","expanded":true,"components":[{"type":10,"content":"in %user%"},{"type":9,"components":[{"type":10,"content":"section"}],"accessory":{"type":11,"media":{"url":"%avatar_url%"}}}]},` +
		`{"label":"` + long + `","description":"` + long + `","components":[{"type":10,"content":"long"}]},` +
		`{"label":"Site","description":" %blank% ","components":[{"type":14}]}]}`
	panel := &database.Panel{
		WelcomeMessageUsesComponentsV2: true,
		WelcomeMessageComponents:       strPtr(`[` + collapsible + `,{"type":17,"components":[` + collapsible + `]}]`),
	}

	tree, err := welcomeV2Tree(panel, true)
	require.NoError(t, err)

	got := transformComponentText(tree, componentTextTransform{
		Text:  func(s string) string { return strings.ReplaceAll(s, "%user%", "TEXT") },
		Label: strings.NewReplacer("%user%", "LABEL", "%blank%", "").Replace,
		Url:   func(s string) string { return strings.ReplaceAll(s, "%avatar_url%", "AVATAR") },
	})

	collapsibles := func(tree []component.Component) []component.Collapsible {
		return []component.Collapsible{
			tree[0].ComponentData.(component.Collapsible),
			tree[1].ComponentData.(component.Container).Components[0].ComponentData.(component.Collapsible),
		}
	}

	for _, c := range collapsibles(got) {
		require.Equal(t, 3, *c.Id)
		items := c.Items
		require.Equal(t, "Docs LABEL", items[0].Label)
		require.Equal(t, "For LABEL", *items[0].Description)
		require.True(t, *items[0].Expanded)
		require.Equal(t, "in TEXT", items[0].Components[0].ComponentData.(component.TextDisplay).Content)
		require.Equal(t, "AVATAR", items[0].Components[1].ComponentData.(component.Section).Accessory.ComponentData.(component.Thumbnail).Media.Url)
		require.Equal(t, strings.Repeat("é", collapsibleItemTextLimit), items[1].Label)
		require.Equal(t, strings.Repeat("é", collapsibleItemTextLimit), *items[1].Description)
		require.Nil(t, items[1].Expanded)
		require.Equal(t, "Site", items[2].Label)
		require.Nil(t, items[2].Description)
		require.Equal(t, component.ComponentSeparator, items[2].Components[0].Type)
	}

	for _, c := range collapsibles(tree) {
		require.Equal(t, "Docs %user%", c.Items[0].Label)
		require.Equal(t, "For %user%", *c.Items[0].Description)
		require.Equal(t, "in %user%", c.Items[0].Components[0].ComponentData.(component.TextDisplay).Content)
		require.Equal(t, " %blank% ", *c.Items[2].Description)
	}

	require.Equal(t, []string{"in %user%", "section", "long", "in %user%", "section", "long"}, textDisplayContents(tree), "item labels and descriptions don't count toward the text display budget")
}

func TestWithDefaultAvatar(t *testing.T) {
	opener := user.User{Id: 80351110224678912}
	custom := "https://cdn.discordapp.com/avatars/80351110224678912/abc.webp?size=256"

	tests := []struct {
		name     string
		raw      string
		resolved string
		want     string
	}{
		{"opener without a custom avatar", AvatarUrlPlaceholder, opener.AvatarUrl(256), "https://cdn.discordapp.com/embed/avatars/5.png"},
		{"opener with a custom avatar", AvatarUrlPlaceholder, custom, custom},
		{"other url", "https://example.com/a.png", "https://example.com/a.png", "https://example.com/a.png"},
		{"empty url", "", "", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, withDefaultAvatar(tt.raw, tt.resolved, opener.Id))
		})
	}
}

func TestBuildWelcomeV2ComponentsAppendsEveryAnswer(t *testing.T) {
	authored := []component.Component{component.BuildTextDisplay(component.TextDisplay{Content: "welcome"})}
	buttons := []component.Component{component.BuildButton(component.Button{CustomId: "close"})}

	tests := []struct {
		name      string
		answers   int
		buttons   []component.Component
		wantTotal int
	}{
		{"no answers", 0, buttons, 2},
		{"no answers or buttons", 0, nil, 1},
		{"under the old budget", 3, buttons, 3},
		{"over the old budget", 12, buttons, 3},
		{"no buttons", 12, nil, 2},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fields := make([]embed.EmbedField, tt.answers)
			for i := range fields {
				fields[i] = embed.EmbedField{Name: "Q", Value: "%user% *answer*"}
			}

			got := buildWelcomeV2Components(authored, fields, tt.buttons)
			require.Len(t, got, tt.wantTotal)
			if tt.answers > 0 {
				require.Len(t, got[1].ComponentData.(component.Container).Components, tt.answers)
			}

			if len(tt.buttons) > 0 {
				require.Equal(t, component.ComponentActionRow, got[len(got)-1].Type)
			}
		})
	}
}

func TestBuildWelcomeV2ComponentsAnswersAccent(t *testing.T) {
	container := func(accent *int) component.Component {
		return component.BuildContainer(component.Container{
			AccentColor: accent,
			Components:  []component.Component{textDisplay("welcome")},
		})
	}

	tests := []struct {
		name string
		tree []component.Component
		want *int
	}{
		{"no container", []component.Component{textDisplay("welcome")}, nil},
		{"container without accent", []component.Component{container(nil)}, nil},
		{"black is kept", []component.Component{container(utils.Ptr(0))}, utils.Ptr(0)},
		{"last container wins", []component.Component{container(utils.Ptr(0xff0000)), container(utils.Ptr(0x5865f2)), textDisplay("-# footer")}, utils.Ptr(0x5865f2)},
		{"uncoloured last container", []component.Component{container(utils.Ptr(0xff0000)), container(nil)}, nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildWelcomeV2Components(tt.tree, answerFields("a"), nil)
			require.Equal(t, tt.want, got[len(got)-1].ComponentData.(component.Container).AccentColor)
		})
	}
}

func countComponents(components []component.Component) int {
	n := 0
	for _, c := range components {
		n++
		switch d := c.ComponentData.(type) {
		case component.Container:
			n += countComponents(d.Components)
		case component.ActionRow:
			n += countComponents(d.Components)
		case component.Section:
			n += countComponents(d.Components) + 1
		case component.Collapsible:
			for _, item := range d.Items {
				n += countComponents(item.Components)
			}
		}
	}
	return n
}

func TestBuildWelcomeV2ComponentsUsesTheDashboardReservation(t *testing.T) {
	buttons := []component.Component{
		component.BuildButton(component.Button{CustomId: "close"}),
		component.BuildButton(component.Button{CustomId: "close_with_reason"}),
		component.BuildButton(component.Button{CustomId: "claim"}),
	}

	got := buildWelcomeV2Components(nil, answerFields("1", "2", "3", "4", "5"), buttons)
	require.Equal(t, 10, countComponents(got))
}

func v2ClaimRow() component.Component {
	return component.BuildActionRow(
		component.BuildButton(component.Button{CustomId: "close"}),
		component.BuildButton(component.Button{CustomId: "claim"}),
	)
}

func TestWelcomeMessageEditData(t *testing.T) {
	v2Flags := int(message.FlagComponentsV2)

	tests := []struct {
		name         string
		msg          message.Message
		wantFlags    float64
		wantEmbeds   int
		wantMentions bool
	}{
		{
			name: "components v2",
			msg: message.Message{
				Flags:      v2Flags,
				Embeds:     []embed.Embed{{Title: "stale"}},
				Components: []component.Component{component.BuildTextDisplay(component.TextDisplay{Content: "hi @everyone"}), v2ClaimRow()},
			},
			wantFlags:    float64(v2Flags),
			wantEmbeds:   0,
			wantMentions: true,
		},
		{
			name: "classic keeps embeds and leaves mentions alone",
			msg: message.Message{
				Flags:      0,
				Embeds:     []embed.Embed{{Title: "welcome"}},
				Components: []component.Component{v2ClaimRow()},
			},
			wantFlags:    0,
			wantEmbeds:   1,
			wantMentions: false,
		},
		{
			name: "classic echoes the flags already set",
			msg: message.Message{
				Flags:      int(message.FlagSupressEmbeds),
				Embeds:     []embed.Embed{{Title: "welcome"}},
				Components: []component.Component{v2ClaimRow()},
			},
			wantFlags:  float64(message.FlagSupressEmbeds),
			wantEmbeds: 1,
		},
		{
			name:       "classic without embeds sends an empty array",
			msg:        message.Message{Components: []component.Component{v2ClaimRow()}},
			wantEmbeds: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw, err := json.Marshal(welcomeMessageEditData(tt.msg))
			require.NoError(t, err)

			var body map[string]any
			require.NoError(t, json.Unmarshal(raw, &body))

			require.Equal(t, tt.wantFlags, body["flags"])
			require.IsType(t, []any{}, body["embeds"], "embeds must serialise as an array, not null")
			require.Len(t, body["embeds"], tt.wantEmbeds)

			mentions, present := body["allowed_mentions"]
			require.Equal(t, tt.wantMentions, present)
			if present {
				require.Equal(t, map[string]any{"replied_user": false}, mentions)
			}
		})
	}
}

func TestReplaceButton(t *testing.T) {
	unclaim := component.BuildButton(component.Button{CustomId: "unclaim"})

	tests := []struct {
		name       string
		components []component.Component
		fromId     string
		want       bool
	}{
		{"classic message", []component.Component{v2ClaimRow()}, "claim", true},
		{
			"v2 message with container and text before the row",
			[]component.Component{
				component.BuildContainer(component.Container{Components: []component.Component{component.BuildTextDisplay(component.TextDisplay{Content: "x"})}}),
				component.BuildTextDisplay(component.TextDisplay{Content: "answer"}),
				v2ClaimRow(),
			},
			"claim",
			true,
		},
		{"button absent", []component.Component{v2ClaimRow()}, "unclaim", false},
		{"no components", nil, "claim", false},
		{"no action row", []component.Component{component.BuildTextDisplay(component.TextDisplay{Content: "x"})}, "claim", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, replaceButton(tt.components, tt.fromId, unclaim))

			if tt.want {
				row := tt.components[len(tt.components)-1].ComponentData.(component.ActionRow)
				require.Equal(t, "unclaim", row.Components[1].ComponentData.(component.Button).CustomId)
				require.Equal(t, "close", row.Components[0].ComponentData.(component.Button).CustomId)
			}
		})
	}
}

type premiumCommandContext struct {
	registry.CommandContext
	tier premium.PremiumTier
}

func (c premiumCommandContext) PremiumTier() premium.PremiumTier { return c.tier }
func (c premiumCommandContext) GuildId() uint64                  { return 1 }
func (c premiumCommandContext) Worker() *worker.Context          { return &worker.Context{} }

type countingLookupClient struct {
	premium.MockLookupClient
	lookups int
}

func (c *countingLookupClient) GetTierByGuildIdWithSource(ctx context.Context, guildId uint64, token string, rl *ratelimit.Ratelimiter) (premium.PremiumTier, model.EntitlementSource, error) {
	c.lookups++
	return c.MockLookupClient.GetTierByGuildIdWithSource(ctx, guildId, token, rl)
}

func TestShouldRewriteClassicWelcome(t *testing.T) {
	classicMsg := message.Message{}
	v2Msg := message.Message{Flags: int(message.FlagComponentsV2)}
	classicPanel := &database.Panel{}
	v2Panel := &database.Panel{WelcomeMessageUsesComponentsV2: true, WelcomeMessageComponents: strPtr(`[{"type":10,"content":"hello"}]`)}

	tests := []struct {
		name       string
		msg        message.Message
		panel      *database.Panel
		tier       premium.PremiumTier
		source     model.EntitlementSource
		want       bool
		wantLookup bool
	}{
		{"classic message, classic panel", classicMsg, classicPanel, premium.Premium, model.EntitlementSourceDiscord, true, false},
		{"classic message, v2 panel", classicMsg, v2Panel, premium.Premium, model.EntitlementSourceDiscord, false, true},
		{"classic message, v2 panel, voting premium", classicMsg, v2Panel, premium.Premium, model.EntitlementSourceVoting, true, true},
		{"classic message, v2 panel, no premium", classicMsg, v2Panel, premium.None, model.EntitlementSourceDiscord, true, false},
		{"v2 message, classic panel", v2Msg, classicPanel, premium.Premium, model.EntitlementSourceDiscord, false, false},
		{"v2 message, v2 panel", v2Msg, v2Panel, premium.Premium, model.EntitlementSourceDiscord, false, false},
	}

	previous := utils.PremiumClient
	t.Cleanup(func() { utils.PremiumClient = previous })

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &countingLookupClient{MockLookupClient: premium.NewMockLookupClient(tt.tier, tt.source)}
			utils.PremiumClient = client

			cmd := premiumCommandContext{tier: tt.tier}
			require.Equal(t, tt.want, ShouldRewriteClassicWelcome(context.Background(), cmd, database.Ticket{}, tt.msg, tt.panel))
			require.Equal(t, tt.wantLookup, client.lookups > 0)
		})
	}
}

type messageCommandContext struct {
	registry.CommandContext
}

func (messageCommandContext) GetMessage(id i18n.MessageId, _ ...any) string { return string(id) }

func TestWelcomeButtons(t *testing.T) {
	tests := []struct {
		name     string
		panel    *database.Panel
		isThread bool
		want     []string
	}{
		{"nil panel shows every button", nil, false, []string{"close", "close_with_reason", "claim"}},
		{"channel ticket", &database.Panel{}, false, []string{"close", "close_with_reason", "claim"}},
		{"thread ticket has no claim", &database.Panel{}, true, []string{"close", "close_with_reason"}},
		{"close hidden", &database.Panel{HideCloseButton: true}, false, []string{"close_with_reason", "claim"}},
		{"close with reason hidden", &database.Panel{HideCloseWithReasonButton: true}, false, []string{"close", "claim"}},
		{"claim hidden", &database.Panel{HideClaimButton: true}, false, []string{"close", "close_with_reason"}},
		{"everything hidden", &database.Panel{HideCloseButton: true, HideCloseWithReasonButton: true, HideClaimButton: true}, false, nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			for _, c := range welcomeButtons(messageCommandContext{}, tt.panel, tt.isThread) {
				got = append(got, c.ComponentData.(component.Button).CustomId)
			}

			require.Equal(t, tt.want, got)
		})
	}
}

type capturedRequest struct {
	method string
	body   map[string]any
}

type captureTransport struct {
	response string
	statuses []int
	requests []capturedRequest
}

const transportFailure = -1

func (c *captureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	captured := capturedRequest{method: req.Method}
	if req.Body != nil {
		raw, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}

		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &captured.body); err != nil {
				return nil, err
			}
		}
	}

	status := http.StatusOK
	if len(c.requests) < len(c.statuses) {
		status = c.statuses[len(c.requests)]
	}

	c.requests = append(c.requests, captured)

	if status == transportFailure {
		return nil, errors.New("timeout awaiting response headers")
	}

	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(c.response)),
		Request:    req,
	}, nil
}

func (c *captureTransport) bodies(method string) []map[string]any {
	var bodies []map[string]any
	for _, r := range c.requests {
		if r.method == method {
			bodies = append(bodies, r.body)
		}
	}

	return bodies
}

func captureDiscordRequests(t *testing.T, response string, statuses ...int) *captureTransport {
	t.Helper()

	transport := &captureTransport{response: response, statuses: statuses}
	previous := request.Client.Transport
	request.Client.Transport = transport
	t.Cleanup(func() { request.Client.Transport = previous })

	return transport
}

func rowCustomIds(t *testing.T, row any) []string {
	t.Helper()

	data := row.(map[string]any)
	require.Equal(t, float64(component.ComponentActionRow), data["type"])

	var ids []string
	for _, button := range data["components"].([]any) {
		ids = append(ids, button.(map[string]any)["custom_id"].(string))
	}

	return ids
}

type welcomeCommandContext struct {
	premiumCommandContext
}

func (welcomeCommandContext) GetMessage(id i18n.MessageId, _ ...any) string { return string(id) }
func (welcomeCommandContext) GetColour(customisation.Colour) *int           { return nil }
func (welcomeCommandContext) ToErrorContext() errorcontext.WorkerErrorContext {
	return errorcontext.WorkerErrorContext{}
}

func welcomeTicket() database.Ticket {
	channelId := uint64(7)
	return database.Ticket{Id: 5, GuildId: 1, UserId: 80351110224678912, ChannelId: &channelId}
}

func containerTexts(t *testing.T, raw any) []string {
	t.Helper()
	container := raw.(map[string]any)
	require.Equal(t, float64(component.ComponentContainer), container["type"])

	var texts []string
	for _, child := range container["components"].([]any) {
		texts = append(texts, child.(map[string]any)["content"].(string))
	}
	return texts
}

func TestSendWelcomeMessageV2Payload(t *testing.T) {
	transport := captureDiscordRequests(t, `{"id":"42"}`)

	tree := []component.Component{textDisplay("Hello %custom% %user%")}
	formData := map[database.FormInput]string{{Id: 1, Label: "Q"}: "@everyone <@&123> %custom% %user%"}
	cmd := welcomeCommandContext{premiumCommandContext{tier: premium.Premium}}

	id, rejected, err := sendWelcomeMessageV2(context.Background(), cmd, welcomeTicket(), &database.Panel{}, tree, formData, map[string]string{"custom": "X"})
	require.NoError(t, err)
	require.False(t, rejected)
	require.Equal(t, uint64(42), id)

	posts := transport.bodies(http.MethodPost)
	require.Len(t, posts, 1)

	body := posts[0]
	require.Equal(t, float64(message.FlagComponentsV2), body["flags"])
	require.Equal(t, map[string]any{"replied_user": false}, body["allowed_mentions"])
	require.Equal(t, "w7", body["nonce"])
	require.Equal(t, true, body["enforce_nonce"])
	require.NotContains(t, body, "embeds")

	components := body["components"].([]any)
	require.Len(t, components, 3)
	require.Equal(t, "Hello X <@80351110224678912>", components[0].(map[string]any)["content"])
	require.Equal(t, "**Q**\n@everyone <@&123> %custom% %user%", containerTexts(t, components[1])[0], "form answers are never substituted")
	require.Equal(t, []string{"close", "close_with_reason", "claim"}, rowCustomIds(t, components[2]))
}

func TestSendWelcomeMessageFallsBackToClassic(t *testing.T) {
	transport := captureDiscordRequests(t, `{"id":"42"}`, http.StatusBadRequest, http.StatusOK)

	previous := utils.PremiumClient
	t.Cleanup(func() { utils.PremiumClient = previous })
	client := premium.NewMockLookupClient(premium.Premium, model.EntitlementSourceDiscord)
	utils.PremiumClient = &client

	panel := &database.Panel{WelcomeMessageUsesComponentsV2: true, WelcomeMessageComponents: strPtr(`[{"type":10,"content":"Hello %custom%"}]`)}
	formData := map[database.FormInput]string{{Id: 1, Label: "Q"}: "a"}
	cmd := welcomeCommandContext{premiumCommandContext{tier: premium.Premium}}

	id, err := SendWelcomeMessage(context.Background(), cmd, welcomeTicket(), "subject", panel, formData, map[string]string{"custom": "X"})
	require.NoError(t, err)
	require.Equal(t, uint64(42), id)

	posts := transport.bodies(http.MethodPost)
	require.Len(t, posts, 2)
	require.Equal(t, float64(message.FlagComponentsV2), posts[0]["flags"])

	components := posts[0]["components"].([]any)
	require.Len(t, components, 3)
	require.Equal(t, "Hello X", components[0].(map[string]any)["content"])
	require.Equal(t, []string{"**Q**\na"}, containerTexts(t, components[1]))
	require.Equal(t, []string{"close", "close_with_reason", "claim"}, rowCustomIds(t, components[2]))

	require.NotContains(t, posts[1], "flags")
	require.Len(t, posts[1]["embeds"], 2)
	require.Equal(t, "subject", posts[1]["embeds"].([]any)[0].(map[string]any)["title"])
}

func TestSendWelcomeMessageV2Failures(t *testing.T) {
	previousDelay := welcomeRetryDelay
	welcomeRetryDelay = 0
	t.Cleanup(func() { welcomeRetryDelay = previousDelay })

	previous := utils.PremiumClient
	t.Cleanup(func() { utils.PremiumClient = previous })
	client := premium.NewMockLookupClient(premium.Premium, model.EntitlementSourceDiscord)
	utils.PremiumClient = &client

	tests := []struct {
		name     string
		statuses []int
		wantV2   int
		wantErr  bool
	}{
		{"rejected falls back to classic", []int{http.StatusBadRequest, http.StatusOK}, 1, false},
		{"rate limited falls back to classic", []int{http.StatusTooManyRequests, http.StatusOK}, 1, false},
		{"server error retries", []int{http.StatusInternalServerError, http.StatusOK}, 2, false},
		{"timeout retries", []int{transportFailure, http.StatusOK}, 2, false},
		{"failed retry never falls back", []int{http.StatusBadGateway, http.StatusBadGateway}, 2, true},
		{"rejected retry never falls back", []int{transportFailure, http.StatusBadRequest}, 2, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			transport := captureDiscordRequests(t, `{"id":"42"}`, tt.statuses...)

			panel := &database.Panel{WelcomeMessageUsesComponentsV2: true, WelcomeMessageComponents: strPtr(`[{"type":10,"content":"Hello"}]`)}
			cmd := welcomeCommandContext{premiumCommandContext{tier: premium.Premium}}

			_, err := SendWelcomeMessage(context.Background(), cmd, welcomeTicket(), "subject", panel, nil, nil)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			posts := transport.bodies(http.MethodPost)
			require.Len(t, posts, 2)

			v2 := 0
			for _, body := range posts {
				if body["flags"] != float64(message.FlagComponentsV2) {
					require.NotContains(t, body, "nonce")
					continue
				}

				v2++
				require.Equal(t, "w7", body["nonce"])
				require.Equal(t, true, body["enforce_nonce"])
			}
			require.Equal(t, tt.wantV2, v2)
		})
	}
}

func TestSendWelcomeMessageClassicAnswersEmbed(t *testing.T) {
	answers := map[database.FormInput]string{{Id: 1, Label: "Q"}: "answer"}

	tests := []struct {
		name       string
		subject    string
		formData   map[database.FormInput]string
		wantEmbeds int
	}{
		{"no answers", "subject", nil, 1},
		{"answers get their own embed", "subject", answers, 2},
		{"no answer fits beside the embed", strings.Repeat("s", embedTotalLimit), answers, 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			transport := captureDiscordRequests(t, `{"id":"42"}`)

			cmd := welcomeCommandContext{premiumCommandContext{tier: premium.Premium}}
			_, err := SendWelcomeMessage(context.Background(), cmd, welcomeTicket(), tt.subject, nil, tt.formData, nil)
			require.NoError(t, err)

			posts := transport.bodies(http.MethodPost)
			require.Len(t, posts, 1)
			require.Len(t, posts[0]["embeds"], tt.wantEmbeds)
		})
	}
}

func TestSendWelcomeMessageClassicLongAnswer(t *testing.T) {
	transport := captureDiscordRequests(t, `{"id":"42"}`)

	answer := strings.Repeat("word ", 600)
	formData := map[database.FormInput]string{{Id: 1, Label: "Q"}: answer}
	cmd := welcomeCommandContext{premiumCommandContext{tier: premium.Premium}}

	_, err := SendWelcomeMessage(context.Background(), cmd, welcomeTicket(), "subject", nil, formData, nil)
	require.NoError(t, err)

	embeds := transport.bodies(http.MethodPost)[0]["embeds"].([]any)
	require.Len(t, embeds, 2)

	var names, values []string
	for _, raw := range embeds[1].(map[string]any)["fields"].([]any) {
		field := raw.(map[string]any)
		names = append(names, field["name"].(string))
		values = append(values, field["value"].(string))
	}

	require.Equal(t, []string{"Q", continuationFieldName, continuationFieldName}, names)
	require.Equal(t, strings.TrimSpace(answer), strings.Join(values, " "))
}

func TestUpdateWelcomeMessageClaimButton(t *testing.T) {
	row := func(toggle string) string {
		return `{"type":1,"components":[{"type":2,"style":4,"label":"close","custom_id":"close"},{"type":2,"style":3,"label":"` + toggle + `","custom_id":"` + toggle + `"}]}`
	}
	classic := func(toggle string) string {
		return `{"id":"2","channel_id":"1","embeds":[{"title":"welcome"}],"components":[` + row(toggle) + `]}`
	}
	collapsible := `{"type":24,"items":[{"label":"FAQ","description":"d","expanded":true,"components":[{"type":10,"content":"x"}]}]}`
	v2 := func(toggle string) string {
		return `{"id":"2","channel_id":"1","flags":32768,"components":[{"type":10,"content":"welcome"},` + collapsible + `,` + row(toggle) + `]}`
	}

	tests := []struct {
		name    string
		msg     string
		claimed bool
		want    string
	}{
		{"classic claim", classic("claim"), true, "unclaim"},
		{"classic unclaim", classic("unclaim"), false, "claim"},
		{"v2 claim", v2("claim"), true, "unclaim"},
		{"v2 unclaim", v2("unclaim"), false, "claim"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			transport := captureDiscordRequests(t, tt.msg)

			channelId, messageId := uint64(1), uint64(2)
			ticket := database.Ticket{ChannelId: &channelId, WelcomeMessageId: &messageId}
			require.NoError(t, UpdateWelcomeMessageClaimButton(context.Background(), &worker.Context{}, messageCommandContext{}, ticket, tt.claimed))

			patches := transport.bodies(http.MethodPatch)
			require.Len(t, patches, 1)

			components := patches[0]["components"].([]any)
			require.Equal(t, []string{"close", tt.want}, rowCustomIds(t, components[len(components)-1]))

			var sent struct{ Components []any }
			require.NoError(t, json.Unmarshal([]byte(tt.msg), &sent))
			require.Equal(t, sent.Components[:len(sent.Components)-1], components[:len(components)-1])
		})
	}
}
