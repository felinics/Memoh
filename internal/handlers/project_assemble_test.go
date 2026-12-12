package handlers

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/felinics/memoh/internal/apperror"
	"github.com/felinics/memoh/internal/projects"
)

func TestReviewedFilesRequireExactSnapshot(t *testing.T) {
	expected := []reviewedProjectFile{
		{Filename: "a.js", RunID: "a", SHA256: "a1"},
		{Filename: "b.css", RunID: "b", SHA256: "b1"},
	}
	outputs := []projects.Output{
		{Filename: "a.js", RunID: "a", SHA256: "a1", Content: "first"},
		{Filename: "b.css", RunID: "b", SHA256: "b1", Content: "second"},
	}
	got, ok := reviewedFiles(expected, outputs)
	require.True(t, ok)
	require.Equal(t, map[string][]byte{"a.js": []byte("first"), "b.css": []byte("second")}, got)
	for name, change := range map[string]func(*projects.Output){
		"changed content":     func(o *projects.Output) { o.SHA256 = "new" },
		"different execution": func(o *projects.Output) { o.RunID = "new" },
		"different file":      func(o *projects.Output) { o.Filename = "other" },
		"failed read":         func(o *projects.Output) { o.ErrorCode = "missing" },
	} {
		t.Run(name, func(t *testing.T) {
			next := slices.Clone(outputs)
			change(&next[1])
			files, ok := reviewedFiles(expected, next)
			require.False(t, ok)
			require.Nil(t, files)
		})
	}
	_, ok = reviewedFiles(expected, outputs[:1])
	require.False(t, ok)
}

func TestReviewedReplyRequiresExplicitApprovalAndStillMissingFile(t *testing.T) {
	expected := []reviewedProjectFile{
		{Filename: "a.mjs", RunID: "a", SHA256: "candidate"},
		{Filename: "b.mjs", RunID: "b", SHA256: "existing"},
	}
	files := []projects.Output{
		{
			Filename: "a.mjs", RunID: "a", ErrorCode: string(apperror.CodeWorkspaceFileNotFound),
			Reply: &projects.ReplyCandidate{Content: "from chat", SHA256: "candidate"},
		},
		{Filename: "b.mjs", RunID: "b", Content: "from disk", SHA256: "existing"},
	}
	_, ok := reviewedFiles(expected, files)
	require.False(t, ok)
	expected[0].UseReply = true
	got, ok := reviewedFiles(expected, files)
	require.True(t, ok)
	require.Equal(t, "from chat", string(got["a.mjs"]))
	require.Equal(t, "from disk", string(got["b.mjs"]))
	for _, code := range []string{"", string(apperror.CodeProjectOutputInvalid), string(apperror.CodeWorkspaceUnreachable)} {
		files[0].ErrorCode = code
		_, ok = reviewedFiles(expected, files)
		require.False(t, ok)
	}
	files[0].ErrorCode = string(apperror.CodeWorkspaceFileNotFound)
	files[0].Reply.SHA256 = "changed"
	_, ok = reviewedFiles(expected, files)
	require.False(t, ok)
}
