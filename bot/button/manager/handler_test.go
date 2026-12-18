package manager

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/TicketsBot-cloud/gdl/objects/interaction"
	"github.com/TicketsBot-cloud/worker"
	"github.com/TicketsBot-cloud/worker/bot/button"
	"github.com/TicketsBot-cloud/worker/bot/button/registry"
	"github.com/TicketsBot-cloud/worker/bot/button/registry/matcher"
	cmdcontext "github.com/TicketsBot-cloud/worker/bot/command/context"
	"github.com/stretchr/testify/require"
)

type recordingButtonHandler struct {
	customId *string
}

func (h recordingButtonHandler) Matcher() matcher.Matcher {
	return &matcher.DefaultMatcher{}
}

func (h recordingButtonHandler) Properties() registry.Properties {
	return registry.Properties{Timeout: time.Second}
}

func (h recordingButtonHandler) Execute(ctx *cmdcontext.ButtonContext) {
	*h.customId = ctx.InteractionData.CustomId
}

func TestHandleInteractionRunsButtonHandlers(t *testing.T) {
	for _, componentType := range []string{"2", "26"} {
		t.Run(componentType, func(t *testing.T) {
			var got string
			m := NewButtonManager()
			m.buttonDefaultHandler = recordingButtonHandler{customId: &got}

			var data interaction.MessageComponentInteraction
			raw := `{"id":"1","type":3,"user":{"id":"2"},"data":{"component_type":` + componentType + `,"custom_id":"panel"}}`
			require.NoError(t, json.Unmarshal([]byte(raw), &data))

			responseCh := make(chan button.Response, 1)
			HandleInteraction(context.Background(), m, &worker.Context{}, data, responseCh)

			select {
			case _, open := <-responseCh:
				require.False(t, open)
			case <-time.After(5 * time.Second):
				t.Fatal("the button handler did not run")
			}

			require.Equal(t, "panel", got)
		})
	}
}
