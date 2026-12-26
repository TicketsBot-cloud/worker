package integrations

import (
	"testing"

	"github.com/TicketsBot-cloud/database"
	"github.com/stretchr/testify/require"
)

func TestParseBody(t *testing.T) {
	body := map[string]any{
		"name":   "alice",
		"nested": map[string]any{"level": 3.0},
		"list":   []any{"a"},
		"null":   nil,
	}

	tests := []struct {
		name     string
		path     string
		expected string
	}{
		{name: "top level", path: "name", expected: "alice"},
		{name: "nested", path: "nested.level", expected: "3"},
		{name: "missing key", path: "missing", expected: "N/A"},
		{name: "missing parent", path: "missing.level", expected: "N/A"},
		{name: "parent is a string", path: "name.level", expected: "N/A"},
		{name: "parent is a list", path: "list.0", expected: "N/A"},
		{name: "parent is null", path: "null.level.deeper", expected: "N/A"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parsed := parseBody(body, []database.CustomIntegrationPlaceholder{{Name: "value", JsonPath: tt.path}})
			require.Equal(t, map[string]string{"value": tt.expected}, parsed)
		})
	}
}
