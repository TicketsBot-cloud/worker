package logic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/TicketsBot-cloud/common/model"
	"github.com/TicketsBot-cloud/common/premium"
	"github.com/TicketsBot-cloud/common/sentry"
	"github.com/TicketsBot-cloud/database"
	"github.com/TicketsBot-cloud/gdl/objects/channel/embed"
	"github.com/TicketsBot-cloud/gdl/objects/channel/message"
	"github.com/TicketsBot-cloud/gdl/objects/guild/emoji"
	"github.com/TicketsBot-cloud/gdl/objects/interaction/component"
	"github.com/TicketsBot-cloud/gdl/rest"
	"github.com/TicketsBot-cloud/gdl/rest/request"
	"github.com/TicketsBot-cloud/worker"
	"github.com/TicketsBot-cloud/worker/bot/command/registry"
	"github.com/TicketsBot-cloud/worker/bot/customisation"
	"github.com/TicketsBot-cloud/worker/bot/dbclient"
	"github.com/TicketsBot-cloud/worker/bot/errorcontext"
	"github.com/TicketsBot-cloud/worker/bot/integrations"
	"github.com/TicketsBot-cloud/worker/bot/logging"
	"github.com/TicketsBot-cloud/worker/bot/utils"
	"github.com/TicketsBot-cloud/worker/config"
	"github.com/TicketsBot-cloud/worker/i18n"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
)

// returns msg id
func SendWelcomeMessage(
	ctx context.Context,
	cmd registry.CommandContext,
	ticket database.Ticket,
	subject string,
	panel *database.Panel,
	formData map[database.FormInput]string,
	// Only custom integration placeholders for now - prevent making duplicate requests
	additionalPlaceholders map[string]string,
) (uint64, error) {
	if tree := loadWelcomeV2Tree(ctx, cmd, ticket, panel); tree != nil {
		msgId, rejected, err := sendWelcomeMessageV2(ctx, cmd, ticket, panel, tree, formData, additionalPlaceholders)
		if err == nil {
			return msgId, nil
		}

		// A V2 message Discord didn't reject may still be posted, and a Classic one would then be a second welcome.
		if !rejected {
			return 0, err
		}

		logging.WarnWithContext(err, cmd.ToErrorContext(), zap.Uint64("guild_id", ticket.GuildId), zap.Int("panel_id", panel.PanelId))
	}

	// Build embeds
	welcomeMessageEmbed, err := BuildWelcomeMessageEmbed(ctx, cmd, ticket, subject, panel, additionalPlaceholders)
	if err != nil {
		return 0, err
	}

	embeds := utils.Slice(welcomeMessageEmbed)

	// Put form fields in a separate embed
	fields := getFormDataFields(formData)
	if len(fields) > 0 {
		formAnswersEmbed := embed.NewEmbed().
			SetColorPtr(welcomeMessageEmbed.Color)

		if cmd.PremiumTier() == premium.None {
			formAnswersEmbed.SetFooter(fmt.Sprintf("Powered by %s", config.Conf.Bot.PoweredBy), config.Conf.Bot.IconUrl)
		}

		used := embedTextLength(welcomeMessageEmbed) + embedTextLength(formAnswersEmbed)
		fitted := fitClassicFormAnswers(fields, used)
		for _, field := range fitted {
			formAnswersEmbed.AddField(field.Name, field.Value, field.Inline)
		}

		if len(fitted) > 0 {
			embeds = append(embeds, formAnswersEmbed)
		}
	}

	buttons := welcomeButtons(cmd, panel, ticket.IsThread)

	data := rest.CreateMessageData{
		Embeds: embeds,
	}

	if len(buttons) > 0 {
		data.Components = []component.Component{
			component.BuildActionRow(buttons...),
		}
	}

	// Should never happen
	if ticket.ChannelId == nil {
		return 0, fmt.Errorf("channel is nil")
	}

	msg, err := cmd.Worker().CreateMessageComplex(*ticket.ChannelId, data)
	if err != nil {
		return 0, err
	}

	return msg.Id, nil
}

func welcomeButtons(cmd registry.CommandContext, panel *database.Panel, isThread bool) []component.Component {
	var hideClose, hideCloseWithReason, hideClaim bool
	if panel != nil {
		hideClose = panel.HideCloseButton
		hideCloseWithReason = panel.HideCloseWithReasonButton
		hideClaim = panel.HideClaimButton
	}

	var buttons []component.Component
	if !hideClose {
		buttons = append(buttons, component.BuildButton(component.Button{
			Label:    cmd.GetMessage(i18n.TitleClose),
			CustomId: "close",
			Style:    component.ButtonStyleDanger,
			Emoji:    &emoji.Emoji{Name: "🔒"},
		}))
	}
	if !hideCloseWithReason {
		buttons = append(buttons, component.BuildButton(component.Button{
			Label:    cmd.GetMessage(i18n.TitleCloseWithReason),
			CustomId: "close_with_reason",
			Style:    component.ButtonStyleDanger,
			Emoji:    &emoji.Emoji{Name: "🔒"},
		}))
	}

	if !hideClaim && !isThread {
		buttons = append(buttons, component.BuildButton(component.Button{
			Label:    cmd.GetMessage(i18n.TitleClaim),
			CustomId: "claim",
			Style:    component.ButtonStyleSuccess,
			Emoji:    &emoji.Emoji{Name: "🙋‍♂️"},
		}))
	}

	return buttons
}

func welcomeV2Tree(panel *database.Panel, paidPremium bool) ([]component.Component, error) {
	if panel == nil || !panel.WelcomeMessageUsesComponentsV2 || !paidPremium {
		return nil, nil
	}

	if panel.WelcomeMessageComponents == nil {
		return nil, nil
	}

	var tree []component.Component
	if err := json.Unmarshal([]byte(*panel.WelcomeMessageComponents), &tree); err != nil {
		return nil, fmt.Errorf("unmarshal welcome message components: %w", err)
	}

	if len(tree) == 0 {
		return nil, nil
	}

	return tree, nil
}

func hasPaidPremium(tier premium.PremiumTier, source model.EntitlementSource) bool {
	return tier != premium.None && source != model.EntitlementSourceVoting
}

func loadWelcomeV2Tree(ctx context.Context, cmd registry.CommandContext, ticket database.Ticket, panel *database.Panel) []component.Component {
	if panel == nil || !panel.WelcomeMessageUsesComponentsV2 || cmd.PremiumTier() == premium.None {
		return nil
	}

	tier, source, err := utils.PremiumClient.GetTierByGuildIdWithSource(ctx, cmd.GuildId(), cmd.Worker().Token, cmd.Worker().RateLimiter)
	if err != nil {
		logging.WarnWithContext(err, cmd.ToErrorContext(), zap.Uint64("guild_id", ticket.GuildId), zap.Int("panel_id", panel.PanelId))
		return nil
	}

	tree, err := welcomeV2Tree(panel, hasPaidPremium(tier, source))
	if err != nil {
		logging.WarnWithContext(err, cmd.ToErrorContext(), zap.Uint64("guild_id", ticket.GuildId), zap.Int("panel_id", panel.PanelId))
		return nil
	}

	return tree
}

func sendWelcomeMessageV2(
	ctx context.Context,
	cmd registry.CommandContext,
	ticket database.Ticket,
	panel *database.Panel,
	tree []component.Component,
	formData map[database.FormInput]string,
	additionalPlaceholders map[string]string,
) (msgId uint64, rejected bool, err error) {
	if ticket.ChannelId == nil {
		return 0, true, fmt.Errorf("channel is nil")
	}

	tree = transformComponentText(tree, componentTextTransform{
		Text: func(s string) string {
			return DoPlaceholderSubstitutions(ctx, s, cmd.Worker(), ticket, additionalPlaceholders)
		},
		Label: func(s string) string {
			return DoPlainTextPlaceholderSubstitutions(ctx, s, cmd.Worker(), ticket, additionalPlaceholders)
		},
		Url: func(s string) string {
			return withDefaultAvatar(s, replaceAvatarPlaceholder(cmd.Worker(), ticket, s), ticket.UserId)
		},
	})

	finalTree := buildWelcomeV2Components(tree, getFormDataFields(formData), welcomeButtons(cmd, panel, ticket.IsThread))

	data := rest.CreateMessageData{
		Flags:        message.SumFlags(message.FlagComponentsV2),
		Components:   finalTree,
		Nonce:        "w" + strconv.FormatUint(*ticket.ChannelId, 10),
		EnforceNonce: true,
	}

	msg, err := cmd.Worker().CreateMessageComplex(*ticket.ChannelId, data)
	if err == nil {
		return msg.Id, false, nil
	}

	if isRejection(err) {
		return 0, true, err
	}

	// The first send may still be posted; with the same nonce Discord returns that message instead of posting another.
	time.Sleep(welcomeRetryDelay)
	if msg, err = cmd.Worker().CreateMessageComplex(*ticket.ChannelId, data); err != nil {
		return 0, false, err
	}

	return msg.Id, false, nil
}

var welcomeRetryDelay = 2 * time.Second

// The http-proxy's own failures are 5xx, so a 4xx is Discord refusing the message.
func isRejection(err error) bool {
	var restErr request.RestError
	return errors.As(err, &restErr) && restErr.StatusCode >= 400 && restErr.StatusCode < 500
}

func buildWelcomeV2Components(tree []component.Component, fields []embed.EmbedField, buttons []component.Component) []component.Component {
	headers := make([]string, len(fields))
	needs := make([]int, len(fields))
	reserve := 0
	for i, field := range fields {
		headers[i] = v2AnswerHeader(field)
		needs[i] = utf8.RuneCountInString(headers[i]) + utf8.RuneCountInString(utils.EscapeMarkdown(field.Value))
		reserve += min(needs[i], v2AnswerFloor)
	}

	tree, used := fitTemplateText(tree, v2TextDisplayBudget-reserve)
	allowances := waterFill(needs, v2TextDisplayBudget-used)

	out := make([]component.Component, 0, len(tree)+2)
	out = append(out, tree...)

	if len(fields) > 0 {
		answers := make([]component.Component, len(fields))
		for i, field := range fields {
			value := truncateEscaped(field.Value, allowances[i]-utf8.RuneCountInString(headers[i]))
			answers[i] = component.BuildTextDisplay(component.TextDisplay{
				Content: headers[i] + value,
			})
		}

		out = append(out, component.BuildContainer(component.Container{
			AccentColor: lastContainerAccent(tree),
			Components:  answers,
		}))
	}

	if len(buttons) > 0 {
		out = append(out, component.BuildActionRow(buttons...))
	}

	return out
}

func lastContainerAccent(tree []component.Component) *int {
	for i := len(tree) - 1; i >= 0; i-- {
		if container, ok := tree[i].ComponentData.(component.Container); ok {
			return container.AccentColor
		}
	}

	return nil
}

type componentTextTransform struct {
	Text  func(string) string
	Label func(string) string
	Url   func(string) string
}

func transformComponentText(components []component.Component, t componentTextTransform) []component.Component {
	if components == nil {
		return nil
	}

	out := make([]component.Component, len(components))
	for i, c := range components {
		out[i] = transformComponentTextOne(c, t)
	}

	return out
}

func transformComponentTextOne(c component.Component, t componentTextTransform) component.Component {
	switch data := c.ComponentData.(type) {
	case component.TextDisplay:
		data.Content = expandOrKeepRaw(data.Content, t.Text(data.Content))
		return component.BuildTextDisplay(data)
	case component.Section:
		data.Components = transformComponentText(data.Components, t)
		if data.Accessory.ComponentData != nil {
			data.Accessory = transformComponentTextOne(data.Accessory, t)
		}
		return component.BuildSection(data)
	case component.Container:
		data.Components = transformComponentText(data.Components, t)
		return component.BuildContainer(data)
	case component.ActionRow:
		data.Components = transformComponentText(data.Components, t)
		return component.BuildActionRow(data.Components...)
	case component.Button:
		data.Label = expandOrKeepRaw(data.Label, truncateRunes(t.Label(data.Label), buttonLabelLimit))
		if data.Url != nil {
			resolved := t.Url(*data.Url)
			data.Url = &resolved
		}
		return component.BuildButton(data)
	case component.OverflowMenu:
		groups := make([]component.OverflowMenuGroup, len(data.Groups))
		for i, group := range data.Groups {
			items := make([]component.MenuActionItem, len(group.Components))
			for j, item := range group.Components {
				item.Label = expandOrKeepRaw(item.Label, truncateRunes(t.Label(item.Label), buttonLabelLimit))
				if item.Description != nil {
					if description := truncateRunes(t.Label(*item.Description), menuItemDescriptionLimit); strings.TrimSpace(description) != "" {
						item.Description = &description
					} else {
						item.Description = nil
					}
				}
				if item.Url != nil {
					resolved := t.Url(*item.Url)
					item.Url = &resolved
				}
				items[j] = item
			}
			group.Components = items
			groups[i] = group
		}
		data.Groups = groups
		return component.BuildOverflowMenu(data)
	case component.Collapsible:
		items := make([]component.CollapsibleItem, len(data.Items))
		for i, item := range data.Items {
			item.Label = expandOrKeepRaw(item.Label, truncateRunes(t.Label(item.Label), collapsibleItemTextLimit))
			if item.Description != nil {
				if description := truncateRunes(t.Label(*item.Description), collapsibleItemTextLimit); strings.TrimSpace(description) != "" {
					item.Description = &description
				} else {
					item.Description = nil
				}
			}
			item.Components = transformComponentText(item.Components, t)
			items[i] = item
		}
		data.Items = items
		return component.BuildCollapsible(data)
	case component.Thumbnail:
		data.Media.Url = t.Url(data.Media.Url)
		return component.BuildThumbnail(data)
	case component.MediaGallery:
		items := make([]component.MediaGalleryItem, len(data.Items))
		copy(items, data.Items)
		for i := range items {
			items[i].Media.Url = t.Url(items[i].Media.Url)
		}
		data.Items = items
		return component.BuildMediaGallery(data)
	}

	return c
}

func BuildWelcomeMessageEmbed(
	ctx context.Context,
	cmd registry.CommandContext,
	ticket database.Ticket,
	subject string,
	panel *database.Panel,
	// Only custom integration placeholders for now - prevent making duplicate requests
	additionalPlaceholders map[string]string,
) (*embed.Embed, error) {
	if panel == nil || panel.WelcomeMessageEmbed == nil {
		welcomeMessage := "Thank you for contacting support.\nPlease describe your issue (and provide an invite to your server if applicable) and wait for a response."
		welcomeMessage = DoPlaceholderSubstitutions(ctx, welcomeMessage, cmd.Worker(), ticket, additionalPlaceholders)
		return utils.BuildEmbedRaw(cmd.GetColour(customisation.Green), subject, welcomeMessage, nil, cmd.PremiumTier()), nil
	} else {
		data, err := dbclient.Client.Embeds.GetEmbed(ctx, *panel.WelcomeMessageEmbed)
		if err != nil {
			return nil, err
		}

		fields, err := dbclient.Client.EmbedFields.GetFieldsForEmbed(ctx, *panel.WelcomeMessageEmbed)
		if err != nil {
			return nil, err
		}

		e := BuildCustomEmbed(ctx, cmd.Worker(), ticket, data, fields, FooterPolicyForContext(ctx, cmd), additionalPlaceholders)
		return e, nil
	}
}

func DoPlaceholderSubstitutions(
	ctx context.Context,
	message string,
	worker *worker.Context,
	ticket database.Ticket,
	// Only custom integration placeholders for now - prevent making duplicate requests
	additionalPlaceholders map[string]string,
) string {
	return doPlaceholderSubstitutions(ctx, message, worker, ticket, additionalPlaceholders, false)
}

func DoPlainTextPlaceholderSubstitutions(
	ctx context.Context,
	message string,
	worker *worker.Context,
	ticket database.Ticket,
	additionalPlaceholders map[string]string,
) string {
	return doPlaceholderSubstitutions(ctx, message, worker, ticket, additionalPlaceholders, true)
}

func doPlaceholderSubstitutions(
	ctx context.Context,
	message string,
	worker *worker.Context,
	ticket database.Ticket,
	additionalPlaceholders map[string]string,
	plainTextOnly bool,
) string {
	// Handle escaped placeholders first: \%...\% -> temporary marker
	escapedPlaceholderRegex := regexp.MustCompile(`\\%([a-z_]+(?::[^%\\]+)?)\\%`)
	escapedPlaceholders := make(map[string]string)
	counter := 0
	message = escapedPlaceholderRegex.ReplaceAllStringFunc(message, func(match string) string {
		marker := fmt.Sprintf("\x00ESCAPED_%d\x00", counter)
		// Extract the content between \% and \%
		content := escapedPlaceholderRegex.FindStringSubmatch(match)[1]
		escapedPlaceholders[marker] = fmt.Sprintf("%%%s%%", content)
		counter++
		return marker
	})

	// Process parameterized placeholders first (e.g., %date_days:30%)
	message = doParameterizedSubstitutions(ctx, message, worker, ticket, plainTextOnly)

	// The goroutines below reassign message, so lookups are picked from a copy.
	original := message

	var lock sync.Mutex

	// do DB lookups in parallel
	group, _ := errgroup.WithContext(ctx)
	for placeholder, f := range substitutions {
		placeholder := placeholder
		f := f

		if plainTextOnly {
			if _, isMarkup := markupPlaceholders[placeholder]; isMarkup {
				continue
			}
		}

		formatted := fmt.Sprintf("%%%s%%", placeholder)

		if strings.Contains(original, formatted) {
			group.Go(func() error {
				ctx, cancel := context.WithTimeout(ctx, substitutionTimeout)
				defer cancel()

				replacement := f(ctx, worker, ticket)

				lock.Lock()
				message = strings.Replace(message, formatted, replacement, -1)
				lock.Unlock()

				return nil
			})
		}
	}

	for placeholder, replacement := range additionalPlaceholders {
		formatted := fmt.Sprintf("%%%s%%", placeholder)
		lock.Lock()
		message = strings.Replace(message, formatted, replacement, -1)
		lock.Unlock()
	}

	if err := group.Wait(); err != nil {
		sentry.Error(err)
	}

	// Restore escaped placeholders
	for marker, literal := range escapedPlaceholders {
		message = strings.Replace(message, marker, literal, -1)
	}

	return message
}

type integrationPlaceholderResult struct {
	Placeholders map[string]string
	UserErrors   []string // messages an integration explicitly asked to show the ticket opener
}

func fetchCustomIntegrationPlaceholders(
	ctx context.Context,
	ticket database.Ticket,
	formAnswers map[string]*string,
) (integrationPlaceholderResult, error) {
	// Custom integrations
	guildIntegrations, err := dbclient.Client.CustomIntegrationGuilds.GetGuildIntegrations(ctx, ticket.GuildId)
	if err != nil {
		return integrationPlaceholderResult{}, err
	}

	// Fetch integrations
	if len(guildIntegrations) > 0 {
		integrationIds := make([]int, len(guildIntegrations))
		for i, integration := range guildIntegrations {
			integrationIds[i] = integration.Id
		}

		placeholders, err := dbclient.Client.CustomIntegrationPlaceholders.GetAllActivatedInGuild(ctx, ticket.GuildId)
		if err != nil {
			return integrationPlaceholderResult{}, err
		}

		// Determine which integrations we need to fetch
		placeholderMap := make(map[int][]database.CustomIntegrationPlaceholder) // integration_id -> []Placeholder
		for _, placeholder := range placeholders {
			if _, ok := placeholderMap[placeholder.IntegrationId]; !ok {
				placeholderMap[placeholder.IntegrationId] = []database.CustomIntegrationPlaceholder{}
			}

			placeholderMap[placeholder.IntegrationId] = append(placeholderMap[placeholder.IntegrationId], placeholder)
		}

		secrets, err := dbclient.Client.CustomIntegrationSecretValues.GetAll(ctx, ticket.GuildId, integrationIds)
		if err != nil {
			return integrationPlaceholderResult{}, err
		}

		headers, err := dbclient.Client.CustomIntegrationHeaders.GetAll(ctx, integrationIds)
		if err != nil {
			return integrationPlaceholderResult{}, err
		}

		// Replace placeholders
		group, _ := errgroup.WithContext(ctx)

		var lock sync.Mutex
		m := make(map[string]string) // Merge responses into 1 map
		var failedIntegrationIds []int
		var userErrors []string

		for _, integration := range guildIntegrations {
			integration := integration
			integrationSecrets := secrets[integration.Id]

			group.Go(func() error {
				response, err := integrations.Fetch(ctx, integration, ticket, integrationSecrets, headers[integration.Id], placeholderMap[integration.Id], formAnswers)

				lock.Lock()
				defer lock.Unlock()

				if err != nil {
					// A single failing integration shouldn't discard every other
					// integration's already-fetched placeholders, so don't fail the group.
					failedIntegrationIds = append(failedIntegrationIds, integration.Id)
					for _, placeholder := range placeholderMap[integration.Id] {
						m[placeholder.Name] = "N/A"
					}

					var intErr *integrations.IntegrationError
					if errors.As(err, &intErr) && intErr.Message != "" {
						userErrors = append(userErrors, sanitizeIntegrationErrorMessage(intErr.Message))
					}

					return nil
				}

				for key, value := range response {
					m[key] = value
				}

				return nil
			})
		}

		_ = group.Wait() // closures above never return a non-nil error; only used to block until done

		if len(failedIntegrationIds) > 0 {
			logging.WarnWithContext(
				fmt.Errorf("failed to fetch %d/%d custom integration(s)", len(failedIntegrationIds), len(guildIntegrations)),
				errorcontext.WorkerErrorContext{Guild: ticket.GuildId, User: ticket.UserId, Channel: utils.ValueOrZero(ticket.ChannelId)},
				zap.Int("ticket_id", ticket.Id),
				zap.Ints("integration_ids", failedIntegrationIds),
			)
		}

		return integrationPlaceholderResult{Placeholders: m, UserErrors: userErrors}, nil
	} else {
		return integrationPlaceholderResult{Placeholders: make(map[string]string)}, nil
	}
}

// TODO: Error handling
type PlaceholderSubstitutionFunc func(context.Context, *worker.Context, database.Ticket) string

// ParameterizedPlaceholderFunc handles placeholders with optional parameters
// params will be empty slice for non-parameterized usage
type ParameterizedPlaceholderFunc func(ctx context.Context, worker *worker.Context, ticket database.Ticket, params []string) string

const substitutionTimeout = time.Millisecond * 1500

// Regex to match parameterized placeholders: %name% or %name:param% or %name:param1:param2%
var parameterizedPlaceholderRegex = regexp.MustCompile(`%([a-z_]+):([^%]+)%`)

// parameterizedSubstitutions maps placeholder base names to parameterized functions
var parameterizedSubstitutions = map[string]ParameterizedPlaceholderFunc{
	// %date_days:N% or %date_days:N:FORMAT%
	"date_days": func(ctx context.Context, worker *worker.Context, ticket database.Ticket, params []string) string {
		if len(params) < 1 {
			return ""
		}
		days, err := ParseOffset(params[0])
		if err != nil {
			return ""
		}
		targetTime := time.Now().AddDate(0, 0, days)
		format := DiscordFormatShortDate
		if len(params) >= 2 {
			format = ValidateDiscordFormat(params[1])
		}
		return FormatDiscordTimestamp(targetTime.Unix(), format)
	},

	// %date_weeks:N% or %date_weeks:N:FORMAT%
	"date_weeks": func(ctx context.Context, worker *worker.Context, ticket database.Ticket, params []string) string {
		if len(params) < 1 {
			return ""
		}
		weeks, err := ParseOffset(params[0])
		if err != nil {
			return ""
		}
		targetTime := time.Now().AddDate(0, 0, weeks*7)
		format := DiscordFormatShortDate
		if len(params) >= 2 {
			format = ValidateDiscordFormat(params[1])
		}
		return FormatDiscordTimestamp(targetTime.Unix(), format)
	},

	// %date_months:N% or %date_months:N:FORMAT%
	"date_months": func(ctx context.Context, worker *worker.Context, ticket database.Ticket, params []string) string {
		if len(params) < 1 {
			return ""
		}
		months, err := ParseOffset(params[0])
		if err != nil {
			return ""
		}
		targetTime := time.Now().AddDate(0, months, 0)
		format := DiscordFormatShortDate
		if len(params) >= 2 {
			format = ValidateDiscordFormat(params[1])
		}
		return FormatDiscordTimestamp(targetTime.Unix(), format)
	},

	// %date_timestamp:UNIX% or %date_timestamp:UNIX:FORMAT%
	"date_timestamp": func(ctx context.Context, worker *worker.Context, ticket database.Ticket, params []string) string {
		if len(params) < 1 {
			return ""
		}
		ts, err := ParseTimestamp(params[0])
		if err != nil {
			return ""
		}
		format := DiscordFormatShortDate
		if len(params) >= 2 {
			format = ValidateDiscordFormat(params[1])
		}
		return FormatDiscordTimestamp(ts, format)
	},

	// %timestamp_days:N% - Raw timestamp N days from now
	"timestamp_days": func(ctx context.Context, worker *worker.Context, ticket database.Ticket, params []string) string {
		if len(params) < 1 {
			return strconv.FormatInt(time.Now().Unix(), 10)
		}
		days, err := ParseOffset(params[0])
		if err != nil {
			return ""
		}
		targetTime := time.Now().AddDate(0, 0, days)
		return strconv.FormatInt(targetTime.Unix(), 10)
	},
}

// doParameterizedSubstitutions processes parameterized placeholders in the message
func doParameterizedSubstitutions(
	ctx context.Context,
	message string,
	worker *worker.Context,
	ticket database.Ticket,
	plainTextOnly bool,
) string {
	// Find all parameterized placeholder matches
	matches := parameterizedPlaceholderRegex.FindAllStringSubmatchIndex(message, -1)
	if len(matches) == 0 {
		return message
	}

	// Process matches in reverse order to preserve indices
	for i := len(matches) - 1; i >= 0; i-- {
		match := matches[i]
		placeholderName := message[match[2]:match[3]]

		// Check if this is a parameterized placeholder we handle
		handler, exists := parameterizedSubstitutions[placeholderName]
		if !exists {
			continue
		}

		if plainTextOnly {
			if _, isMarkup := markupPlaceholders[placeholderName]; isMarkup {
				continue
			}
		}

		// Extract parameters
		paramString := message[match[4]:match[5]]
		params := strings.Split(paramString, ":")

		// Call the handler
		replacement := handler(ctx, worker, ticket, params)

		// Replace in message
		message = message[:match[0]] + replacement + message[match[1]:]
	}

	return message
}

const AvatarUrlPlaceholder = "%avatar_url%"

const defaultAvatarUrl = "https://cdn.discordapp.com/embed/avatars/0.png"

var markupPlaceholders = map[string]struct{}{
	"user":                          {},
	"channel":                       {},
	"time":                          {},
	"date":                          {},
	"datetime":                      {},
	"discord_account_creation_date": {},
	"discord_account_age":           {},
	"date_days":                     {},
	"date_weeks":                    {},
	"date_months":                   {},
	"date_timestamp":                {},
}

var substitutions = map[string]PlaceholderSubstitutionFunc{
	"user_id": func(ctx context.Context, worker *worker.Context, ticket database.Ticket) string {
		return strconv.FormatUint(ticket.UserId, 10)
	},
	"user": func(ctx context.Context, worker *worker.Context, ticket database.Ticket) string {
		return fmt.Sprintf("<@%d>", ticket.UserId)
	},
	"ticket_id": func(ctx context.Context, worker *worker.Context, ticket database.Ticket) string {
		return strconv.Itoa(ticket.Id)
	},
	"channel": func(ctx context.Context, worker *worker.Context, ticket database.Ticket) string {
		if ticket.ChannelId == nil {
			return ""
		}

		return fmt.Sprintf("<#%d>", *ticket.ChannelId)
	},
	"username": func(ctx context.Context, worker *worker.Context, ticket database.Ticket) string {
		user, _ := worker.GetUser(ticket.UserId)
		return user.Username
	},
	"nickname": func(ctx context.Context, worker *worker.Context, ticket database.Ticket) string {
		member, _ := worker.GetGuildMember(ticket.GuildId, ticket.UserId)
		return member.Nick
	},
	"server": func(ctx context.Context, worker *worker.Context, ticket database.Ticket) string {
		guild, _ := worker.GetGuild(ticket.GuildId)
		return guild.Name
	},
	"open_tickets": func(ctx context.Context, _ *worker.Context, ticket database.Ticket) string {
		open, _ := dbclient.Client.Tickets.GetGuildOpenTickets(ctx, ticket.GuildId)
		return strconv.Itoa(len(open))
	},
	"total_tickets": func(ctx context.Context, _ *worker.Context, ticket database.Ticket) string {
		count, _ := dbclient.Client.Tickets.GetTotalTicketCount(ctx, ticket.GuildId)
		return strconv.Itoa(count)
	},
	"user_open_tickets": func(ctx context.Context, worker *worker.Context, ticket database.Ticket) string {
		count, _ := dbclient.Client.Tickets.GetOpenCountByUser(ctx, ticket.GuildId, ticket.UserId)
		return strconv.Itoa(count)
	},
	"user_total_tickets": func(ctx context.Context, worker *worker.Context, ticket database.Ticket) string {
		tickets, _ := dbclient.Client.Tickets.GetTotalCountByUser(ctx, ticket.GuildId, ticket.UserId)
		return strconv.Itoa(tickets)
	},
	"ticket_limit": func(ctx context.Context, _ *worker.Context, ticket database.Ticket) string {
		var panelLimit uint8
		if ticket.PanelId != nil {
			panel, err := dbclient.Client.Panel.GetById(ctx, *ticket.PanelId)
			if err == nil && panel.TicketLimit != nil {
				panelLimit = *panel.TicketLimit
			}
		}

		guildLimit := database.DefaultTicketLimit
		if settings, err := dbclient.Client.Settings.Get(ctx, ticket.GuildId); err == nil {
			guildLimit = settings.TicketLimit
		}

		effective := guildLimit
		if panelLimit > 0 && (effective == 0 || panelLimit < effective) {
			effective = panelLimit
		}

		if effective == 0 {
			return "unlimited"
		}

		return strconv.Itoa(int(effective))
	},
	"rating_count": func(ctx context.Context, _ *worker.Context, ticket database.Ticket) string {
		ctx, cancel := context.WithTimeout(context.Background(), substitutionTimeout)
		defer cancel()

		ratingCount, _ := dbclient.Client.ServiceRatings.GetCount(ctx, ticket.GuildId)
		return strconv.Itoa(ratingCount)
	},
	"average_rating": func(ctx context.Context, _ *worker.Context, ticket database.Ticket) string {
		average, _ := dbclient.Client.ServiceRatings.GetAverage(ctx, ticket.GuildId)
		return fmt.Sprintf("%.1f", average)
	},
	"time": func(ctx context.Context, worker *worker.Context, ticket database.Ticket) string {
		return fmt.Sprintf("<t:%d:t>", time.Now().Unix())
	},
	"date": func(ctx context.Context, worker *worker.Context, ticket database.Ticket) string {
		return fmt.Sprintf("<t:%d:d>", time.Now().Unix())
	},
	"datetime": func(ctx context.Context, worker *worker.Context, ticket database.Ticket) string {
		return fmt.Sprintf("<t:%d:f>", time.Now().Unix())
	},
	"timestamp": func(ctx context.Context, worker *worker.Context, ticket database.Ticket) string {
		return strconv.FormatInt(time.Now().Unix(), 10)
	},
	"first_response_time_weekly": func(ctx context.Context, worker *worker.Context, ticket database.Ticket) string {
		if !worker.IsWhitelabel { // If whitelabel, the bot must be premium, so we don't need to do extra checks
			premiumTier, err := utils.PremiumClient.GetTierByGuildId(ctx, ticket.GuildId, true, worker.Token, worker.RateLimiter)
			if err != nil {
				sentry.Error(err)
				return ""
			}

			if premiumTier == premium.None {
				return ""
			}
		}

		data, err := dbclient.Client.FirstResponseTime.GetAverageTripleWindow(ctx, ticket.GuildId)
		if err != nil {
			sentry.Error(err)
			return ""
		}

		return utils.FormatNullableTime(data.Weekly)
	},
	"first_response_time_monthly": func(ctx context.Context, worker *worker.Context, ticket database.Ticket) string {
		if !worker.IsWhitelabel { // If whitelabel, the bot must be premium, so we don't need to do extra checks
			premiumTier, err := utils.PremiumClient.GetTierByGuildId(ctx, ticket.GuildId, true, worker.Token, worker.RateLimiter)
			if err != nil {
				sentry.Error(err)
				return ""
			}

			if premiumTier == premium.None {
				return ""
			}
		}

		data, err := dbclient.Client.FirstResponseTime.GetAverageTripleWindow(ctx, ticket.GuildId)
		if err != nil {
			sentry.Error(err)
			return ""
		}

		return utils.FormatNullableTime(data.Monthly)
	},
	"first_response_time_all_time": func(ctx context.Context, worker *worker.Context, ticket database.Ticket) string {
		if !worker.IsWhitelabel { // If whitelabel, the bot must be premium, so we don't need to do extra checks
			premiumTier, err := utils.PremiumClient.GetTierByGuildId(ctx, ticket.GuildId, true, worker.Token, worker.RateLimiter)
			if err != nil {
				sentry.Error(err)
				return ""
			}

			if premiumTier == premium.None {
				return ""
			}
		}

		context, cancel := context.WithTimeout(context.Background(), time.Millisecond*1500)
		defer cancel()

		data, err := dbclient.Client.FirstResponseTime.GetAverageTripleWindow(context, ticket.GuildId)
		if err != nil {
			sentry.Error(err)
			return ""
		}

		return utils.FormatNullableTime(data.AllTime)
	},
	"discord_account_creation_date": func(ctx context.Context, worker *worker.Context, ticket database.Ticket) string {
		return fmt.Sprintf("<t:%d:d>", utils.SnowflakeToTime(ticket.UserId).Unix())
	},
	"discord_account_age": func(ctx context.Context, worker *worker.Context, ticket database.Ticket) string {
		return fmt.Sprintf("<t:%d:R>", utils.SnowflakeToTime(ticket.UserId).Unix())
	},
}

func formAnswersToMap(formData map[database.FormInput]string) map[string]*string {
	// Get form inputs in the same order they are presented on the dashboard
	i := 0
	inputs := make([]database.FormInput, len(formData))
	for input := range formData {
		inputs[i] = input
		i++
	}

	sort.Slice(inputs, func(i, j int) bool {
		return inputs[i].Position < inputs[j].Position
	})

	answers := make(map[string]*string)
	for _, input := range inputs {
		answer, ok := formData[input]
		if ok {
			answers[input.Label] = &answer
		} else {
			answers[input.Label] = nil
		}
	}

	return answers
}

func getFormDataFields(formData map[database.FormInput]string) []embed.EmbedField {
	// Get form inputs in the same order they are presented on the dashboard
	i := 0
	inputs := make([]database.FormInput, len(formData))
	for input := range formData {
		inputs[i] = input
		i++
	}

	sort.Slice(inputs, func(i, j int) bool {
		return inputs[i].Position < inputs[j].Position
	})

	var fields []embed.EmbedField // Can't use len(formData), as form may have changed since modal was opened
	for _, input := range inputs {
		answer, ok := formData[input]
		if strings.TrimSpace(answer) == "" {
			answer = "N/A" // TODO: What should we use here?
		}

		if ok {
			fields = append(fields, embed.EmbedField{
				Name:   input.Label,
				Value:  answer,
				Inline: false,
			})
		}
	}

	return fields
}

const (
	embedTitleLimit      = 256
	embedAuthorNameLimit = 256
	embedFooterTextLimit = 2048
	embedFieldNameLimit  = 256
)

func truncateRunes(s string, limit int) string {
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}

	return string(runes[:limit])
}

// integrationErrorMessageLimit bounds a single integration's error text so a
// guild with several failing integrations can't blow Discord's 4096-char
// embed description limit between them.
const integrationErrorMessageLimit = 500

// integrationErrorReplyLimit is the final cap applied to every integration's
// error text joined together, comfortably under Discord's 4096-char embed
// description limit.
const integrationErrorReplyLimit = 3900

// sanitizeIntegrationErrorMessage prepares a custom integration's own
// { "error": "..." } text for display to the ticket opener. The webhook this
// came from is configured by the guild's admin, but its response is
// third-party content, so it's treated the same as any other untrusted text
// destined for a Discord message. EscapeMarkdown doesn't touch "[" or "]",
// so without escaping those too, "[click here](https://evil.example)" would
// render as a real, clickable masked link inside the bot's own error embed.
func sanitizeIntegrationErrorMessage(message string) string {
	escaped := utils.EscapeMarkdown(message)
	escaped = strings.ReplaceAll(escaped, "[", "\\[")
	escaped = strings.ReplaceAll(escaped, "]", "\\]")
	return truncateRunes(escaped, integrationErrorMessageLimit)
}

type FooterPolicy struct {
	ShowBranding bool
	AllowCustom  bool
}

func FooterPolicyForContext(ctx context.Context, cmd registry.CommandContext) FooterPolicy {
	if cmd.PremiumTier() == premium.None {
		return FooterPolicy{ShowBranding: true}
	}

	_, source, err := utils.PremiumClient.GetTierByGuildIdWithSource(ctx, cmd.GuildId(), cmd.Worker().Token, cmd.Worker().RateLimiter)
	if err != nil {
		sentry.Error(err)
		return FooterPolicy{AllowCustom: true}
	}

	return FooterPolicy{AllowCustom: source != model.EntitlementSourceVoting}
}

func BuildCustomEmbed(
	ctx context.Context, worker *worker.Context,
	ticket database.Ticket,
	customEmbed database.CustomEmbed,
	fields []database.EmbedField,
	footer FooterPolicy,
	// Only custom integration placeholders for now - prevent making duplicate requests
	additionalPlaceholders map[string]string,
) *embed.Embed {
	substitute := func(s string) string {
		if ticket.Id == 0 {
			return s
		}

		return DoPlaceholderSubstitutions(ctx, s, worker, ticket, additionalPlaceholders)
	}

	resolveAvatarUrl := func(url string) string {
		return replaceAvatarPlaceholder(worker, ticket, url)
	}

	plainTextSubstitute := func(s string, limit int) string {
		if ticket.Id == 0 {
			return s
		}

		return truncateRunes(DoPlainTextPlaceholderSubstitutions(ctx, s, worker, ticket, additionalPlaceholders), limit)
	}

	e := &embed.Embed{
		Title:       plainTextSubstitute(utils.ValueOrZero(customEmbed.Title), embedTitleLimit),
		Description: substitute(utils.ValueOrZero(customEmbed.Description)),
		Url:         resolveAvatarUrl(utils.ValueOrZero(customEmbed.Url)),
		Timestamp:   customEmbed.Timestamp,
	}

	if customEmbed.Colour != nil {
		e.SetColor(int(*customEmbed.Colour))
	}

	if footer.ShowBranding {
		e.SetFooter(fmt.Sprintf("Powered by %s", config.Conf.Bot.PoweredBy), config.Conf.Bot.IconUrl)
	} else if footer.AllowCustom && customEmbed.FooterText != nil {
		e.SetFooter(
			plainTextSubstitute(*customEmbed.FooterText, embedFooterTextLimit),
			resolveAvatarUrl(utils.ValueOrZero(customEmbed.FooterIconUrl)),
		)
	}

	if imageUrl := resolveAvatarUrl(utils.ValueOrZero(customEmbed.ImageUrl)); imageUrl != "" {
		e.SetImage(imageUrl)
	}

	if thumbnailUrl := resolveAvatarUrl(utils.ValueOrZero(customEmbed.ThumbnailUrl)); thumbnailUrl != "" {
		e.SetThumbnail(thumbnailUrl)
	}

	if customEmbed.AuthorName != nil {
		if authorName := plainTextSubstitute(*customEmbed.AuthorName, embedAuthorNameLimit); authorName != "" {
			e.SetAuthor(
				authorName,
				resolveAvatarUrl(utils.ValueOrZero(customEmbed.AuthorUrl)),
				resolveAvatarUrl(utils.ValueOrZero(customEmbed.AuthorIconUrl)),
			)
		}
	}

	for _, field := range fields {
		name := plainTextSubstitute(field.Name, embedFieldNameLimit)
		if name == "" {
			name = truncateRunes(field.Name, embedFieldNameLimit)
		}

		e.AddField(name, substitute(field.Value), field.Inline)
	}

	return e
}

func replaceAvatarPlaceholder(worker *worker.Context, ticket database.Ticket, url string) string {
	if url != AvatarUrlPlaceholder {
		return url
	}

	if ticket.UserId == 0 {
		return defaultAvatarUrl
	}

	user, err := worker.GetUser(ticket.UserId)
	if err != nil {
		return defaultAvatarUrl
	}

	return user.AvatarUrl(256)
}

func withDefaultAvatar(raw, resolved string, userId uint64) string {
	if raw != AvatarUrlPlaceholder || resolved != "" {
		return resolved
	}

	return fmt.Sprintf("https://cdn.discordapp.com/embed/avatars/%d.png", (userId>>22)%6)
}
