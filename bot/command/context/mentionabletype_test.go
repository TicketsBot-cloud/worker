package context

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestMentionableTypeString(t *testing.T) {
	tests := []struct {
		name     string
		value    MentionableType
		expected string
	}{
		{name: "user", value: MentionableTypeUser, expected: "member"},
		{name: "role", value: MentionableTypeRole, expected: "role"},
		{name: "out of range", value: MentionableType(42), expected: "unknown"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.expected, tt.value.String())
			require.Equal(t, fmt.Sprint(uint8(tt.value)), fmt.Sprintf("%d", tt.value))
		})
	}
}
