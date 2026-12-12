package projects

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/felinics/memoh/internal/agent/view"
)

func TestSingleCodeBlock(t *testing.T) {
	text := func(s string) view.UIMessage { return view.UIMessage{Type: view.UIMessageText, Content: s} }
	valid := text("```mjs\n  export const x = 42\n```")
	got := singleCodeBlock([]view.UIMessage{valid})
	require.NotNil(t, got)
	require.Equal(t, "  export const x = 42\n", got.Content)
	require.Len(t, got.SHA256, 64)
	require.Equal(t, len(got.Content), got.Size)
	utf := singleCodeBlock([]view.UIMessage{text("```\r\n你好\r\n```\r\n")})
	require.NotNil(t, utf)
	require.Equal(t, "你好\r\n", utf.Content)
	for _, blocks := range [][]view.UIMessage{
		{},
		{valid, valid},
		{{Type: view.UIMessageTool, Content: valid.Content}},
		{{Type: view.UIMessageType("reasoning"), Content: valid.Content}},
		{text("intro\n" + valid.Content)},
		{text(valid.Content + "\nmore")},
		{text(valid.Content + "\n" + valid.Content)},
		{text("```js\nincomplete")},
		{text("```html foo\nx\n```")},
		{text("```\n\n```")},
		{text("```\n" + strings.Repeat("a", MaxFileBytes) + "\n```")},
	} {
		require.Nil(t, singleCodeBlock(blocks))
	}
}
