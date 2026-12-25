package application

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"regexp"
	"strings"
	"time"

	sdk "github.com/felinics/twilight/sdk"

	acpprofile "github.com/felinics/memoh/internal/agent/runtime/external/acp/profile"
	messageevent "github.com/felinics/memoh/internal/chat/event"
	session "github.com/felinics/memoh/internal/chat/thread"
	"github.com/felinics/memoh/internal/db"
	"github.com/felinics/memoh/internal/db/postgres/sqlc"
	"github.com/felinics/memoh/internal/errlog"
	"github.com/felinics/memoh/internal/errs"
	"github.com/felinics/memoh/internal/job"
	"github.com/felinics/memoh/internal/models"
	"github.com/felinics/memoh/internal/models/modelretry"
	"github.com/felinics/memoh/internal/oauthctx"
	"github.com/felinics/memoh/internal/providers"
)

const (
	titleGenerateTimeout = 60 * time.Second
	// titleGenerateMaxTokens caps the title completion. Reasoning models burn
	// budget on hidden thinking before answering, so the cap must clear their
	// thinking plus a short title (provider defaults can be far smaller, which
	// truncates the response to an empty title). But it must also leave room
	// for the prompt on short-context chat models — provider templates still
	// catalog 4097-token ones — or the request is rejected outright. 2048
	// sits between the two failure modes.
	titleGenerateMaxTokens = 2048
)

// titleGenerationPrompt produces short sidebar titles: a noun phrase naming
// the topic, not a summary of the request. Tuned in an offline A/B
// experiment (2026-07, small reasoning models, real first user messages):
// bare rules left models parroting the user's request verbatim with a
// trailing question mark, while worked examples carry the target style.
// Keep the "rules + examples" shape when editing, and keep example inputs
// disjoint from real traffic so the model generalizes instead of copying.
//
// Deliberately no special case for meaningless input (a number, a sticker):
// the model still returns *something* topic-ish for it, and an empty result
// already falls back to the prompt-derived title — whereas a fixed
// placeholder string (the previous rule returned "新对话") collides with the
// UI's own untitled-session label and makes every such session
// indistinguishable in the sidebar.
const titleGenerationPrompt = `Generate a short title for this conversation, in the same language as the user's message.

Rules:
- A noun phrase naming the TOPIC, not a summary of the request.
- Chinese titles: 6-10 characters preferred; never shorter than 4 or longer than 12. English titles: 2-6 words.
- Keep concrete proper nouns (products, technologies, places).
- Prefer concrete specifics over abstract categories: name the actual thing (the damage, the tool, the symptom), not the class of problem.
- Vivid wording from the user's own message may be kept as-is; don't sand casual rants down into officialese.
- For two-entity topics in Chinese, use the "X与Y" form; in English, use "X and Y".
- For Chinese titles, allowed suffixes when one is needed: 分析/解析/介绍/建议/疑问/困惑/误解/修复/控制/设计/差异 — pick by topic nature, or use no suffix. English titles use plain noun phrases.
- No ending punctuation, no quotes.
- Return ONLY the title text.

Examples of the rules (do not copy their content):
- "烤箱预热要多久" → "烤箱预热时长" (concrete noun, no suffix)
- "为什么 Kubernetes 的滚动更新这么慢" → "K8s滚动更新缓慢分析" (technical, suffix 分析)
- "我到底是感冒还是过敏" → "感冒还是过敏性鼻炎" (keep the user's own contrast)
- "无糖可乐里的糖醇是不是更健康" → "无糖与糖醇区别" (two-entity X与Y form)
- "楼下的装修电钻吵了一整周" → "装修电钻噪声困扰" (casual complaint, vivid word kept)

User: `

// SessionService is the interface the application service uses for session metadata updates.
type SessionService interface {
	Get(ctx context.Context, sessionID string) (session.Thread, error)
	UpdateTitleIfUnchanged(ctx context.Context, sessionID, expected, title string) (bool, error)
	UpdateMetadata(ctx context.Context, sessionID string, metadata map[string]any) (session.Thread, error)
	MergeRuntimeMetadata(ctx context.Context, sessionID, runtimeType string, delta map[string]any) (session.Thread, error)
	ExternalIdentity(ctx context.Context, sess session.Thread) (session.ExternalIdentity, error)
}

// SetSessionService configures the session service used for auto title generation.
func (s *Service) SetSessionService(service SessionService) {
	s.sessionService = service
}

// SetEventPublisher configures the event publisher for broadcasting events
// such as session title updates.
func (s *Service) SetEventPublisher(p messageevent.Publisher) {
	s.eventPublisher = p
}

// maybeTitleFromReply runs only after a successful attachment-only turn.
// Use visible answer text, never the attachment payload, reasoning, or tool output.
func (s *Service) maybeTitleFromReply(ctx context.Context, req ChatRequest, messages []sdk.Message) {
	// Query may include a server-generated attachment header even without a caption.
	if req.SkipTitleGeneration || len(req.Attachments) == 0 || strings.TrimSpace(req.RawQuery) != "" || req.UserMessageKind == UserMessageKindSkillActivation {
		return
	}
	if text := replyTitleText(messages); text != "" {
		s.maybeGenerateSessionTitle(context.WithoutCancel(ctx), req, text)
	}
}

func replyTitleText(messages []sdk.Message) string {
	for _, msg := range messages {
		if msg.Role != "assistant" || len(toolCallParts(msg)) > 0 {
			continue
		}
		for _, part := range msg.Content {
			text, ok := part.(sdk.TextPart)
			if !ok {
				continue
			}
			if snippet := strings.TrimSpace(stripMarkdown(text.Text)); snippet != "" {
				return snippet
			}
		}
	}
	return ""
}

// maybeGenerateSessionTitle starts a background unit that gives the session
// an auto-generated title if it has none yet. It is fired when a user
// message is received so the title appears as early as possible without
// blocking the chat flow.
func (s *Service) maybeGenerateSessionTitle(ctx context.Context, req ChatRequest, userQuery string) {
	if req.SkipTitleGeneration {
		return
	}
	sessionID := strings.TrimSpace(req.ThreadID)
	if sessionID == "" || s.sessionService == nil {
		return
	}
	userQuery = strings.TrimSpace(userQuery)
	if userQuery == "" {
		return
	}
	botID := req.BotID
	fromAttachmentReply := len(req.Attachments) > 0 && strings.TrimSpace(req.RawQuery) == ""
	job.Go(ctx, s.logger, "agent.title", job.Options{}, func(ctx context.Context) error {
		return s.generateSessionTitle(ctx, botID, sessionID, userQuery, fromAttachmentReply)
	}, slog.String("bot_id", botID), slog.String("session_id", sessionID))
}

// generateSessionTitle is the body of one title unit.
func (s *Service) generateSessionTitle(ctx context.Context, botID, sessionID, userQuery string, fromAttachmentReply bool) error {
	sess, err := s.sessionService.Get(ctx, sessionID)
	if err != nil {
		return errs.Wrap(err, "get session")
	}
	// Only generate a title when the session doesn't have one yet. Reading the
	// DB title (rather than an in-memory cache) keeps this guard restart-safe:
	// a session that already has an LLM-generated title is never re-run, even
	// after a server restart.
	if !shouldGenerateSessionTitle(sess, s.sessionACPAgentID(ctx, sess)) {
		job.Annotate(ctx, slog.String("skipped", "titled"))
		return nil
	}

	// An attachment-only reply can also replace an ACP placeholder accepted
	// above. Keep the existing placeholder policy for text prompts.
	if strings.TrimSpace(sess.Title) == "" || fromAttachmentReply {
		if fallback := fallbackSessionTitle(userQuery); fallback != "" {
			updated, err := s.sessionService.UpdateTitleIfUnchanged(ctx, sessionID, sess.Title, fallback)
			switch {
			case err != nil:
				result := errlog.Event(ctx, "agent.title", errs.Wrap(err, "apply fallback title", slog.String("session_id", sessionID)), errlog.Options{})
				s.logger.LogAttrs(ctx, result.Level, "title gen: failed to apply fallback title", result.Attrs()...)
			case !updated:
				return nil
			default:
				sess.Title = fallback
				s.publishSessionTitleUpdated(botID, sessionID, fallback)
			}
		}
	}

	titleModelID, ownerUserID, err := s.resolveTitleModel(ctx, botID)
	if err != nil {
		return errs.Wrap(err, "load title model profile")
	}
	if titleModelID == "" {
		job.Annotate(ctx, slog.String("skipped", "no_title_model"))
		return nil
	}
	job.Annotate(ctx, slog.String("title_model_id", titleModelID))

	titleModel, provider, err := s.fetchChatModel(ctx, titleModelID)
	if err != nil {
		return errs.Wrap(err, "resolve title model")
	}

	title, err := s.generateTitle(models.WithModelSession(ctx, sessionID), ownerUserID, titleModel, provider, userQuery)
	if err != nil || title == "" {
		return err
	}

	updated, err := s.sessionService.UpdateTitleIfUnchanged(ctx, sessionID, sess.Title, title)
	if err != nil {
		return errs.Wrap(err, "update session title")
	}
	if updated {
		s.publishSessionTitleUpdated(botID, sessionID, title)
	}
	return nil
}

func (s *Service) resolveTitleModel(ctx context.Context, botID string) (modelID, ownerUserID string, err error) {
	if s.queries == nil || s.accountService == nil {
		return "", "", errors.New("title model profile dependencies are not configured")
	}
	parsedBotID, err := db.ParseUUID(botID)
	if err != nil {
		return "", "", err
	}
	bot, err := s.queries.GetBotByID(ctx, parsedBotID)
	if err != nil {
		return "", "", err
	}
	if !bot.OwnerUserID.Valid {
		return "", "", errors.New("bot owner is not configured")
	}
	ownerUserID = bot.OwnerUserID.String()
	account, err := s.accountService.Get(ctx, ownerUserID)
	if err != nil {
		return "", "", err
	}
	return strings.TrimSpace(account.TitleModelID), ownerUserID, nil
}

// shouldGenerateSessionTitle reports whether a session still carries no
// title of its own: none, or the placeholder an ACP session starts with, its
// agent profile's id or display name.
func shouldGenerateSessionTitle(sess session.Thread, acpAgentID string) bool {
	title := strings.TrimSpace(sess.Title)
	if title == "" {
		return true
	}
	if !session.IsACPRuntime(sess) {
		return false
	}

	normalized := acpprofile.NormalizeAgentID(acpAgentID)
	if normalized == "" {
		return false
	}

	if strings.EqualFold(title, normalized) {
		return true
	}
	if profile, ok := acpprofile.Lookup(normalized); ok && strings.EqualFold(title, strings.TrimSpace(profile.DisplayName)) {
		return true
	}
	return false
}

// sessionACPAgentID is the agent profile an ACP session runs, empty for any
// other session or when it cannot be read.
func (s *Service) sessionACPAgentID(ctx context.Context, sess session.Thread) string {
	if s.sessionService == nil || !session.IsACPRuntime(sess) {
		return ""
	}
	identity, err := s.sessionService.ExternalIdentity(ctx, sess)
	if err != nil {
		return ""
	}
	return identity.ACPAgentID
}

const (
	// titlePromptOverheadTokens reserves budget for the fixed prompt text plus
	// protocol framing when sizing the user message against the title model's
	// context window. The prompt is ~400 tokens; the slack covers tokenizer
	// variance.
	titlePromptOverheadTokens = 512
	// titleInputFallbackWindow bounds the user message when the model's
	// context window is unknown (config absent). 8k is below virtually every
	// chat model's real window, so the request stays accepted; without any
	// bound a huge pasted message could overflow an unknown-but-small window
	// and the provider would reject the whole title call, silently leaving
	// the first-line fallback title in place.
	titleInputFallbackWindow = 8192
	// titleInputFloorRunes is the minimum sample kept even when the window
	// cannot cover it (a window smaller than the output reservation). Sending
	// something risks a rejection there, but sending nothing guarantees the
	// fallback title wins.
	titleInputFloorRunes = 1000
)

// boundTitleInput sizes the first user message against the title model's
// context window so prompt + input + the titleGenerateMaxTokens reservation
// always fits. Small-context title models exist (provider templates catalog
// 4096/4097-token ones), and an oversized request is rejected outright —
// which would leave the fallback title in place, defeating long-message
// support exactly on the long messages it exists for.
//
// Messages within budget pass through whole (the common case). Over-budget
// messages keep a head/tail sample — 2/3 head, 1/3 tail — because a pasted
// log or document may state its subject at either end; a pure head cut was
// the old 500-char bug. The rune budget assumes the worst case of ~1 token
// per rune (CJK-heavy text); English over-reserves, which errs safe.
func boundTitleInput(msg string, contextWindowTokens int) string {
	if msg == "" {
		return ""
	}
	if contextWindowTokens <= 0 {
		contextWindowTokens = titleInputFallbackWindow
	}
	budget := contextWindowTokens - titleGenerateMaxTokens - titlePromptOverheadTokens
	if budget < titleInputFloorRunes {
		budget = titleInputFloorRunes
	}
	runes := []rune(msg)
	if len(runes) <= budget {
		return msg
	}
	head := budget * 2 / 3
	tail := budget - head
	return string(runes[:head]) + "\n…\n" + string(runes[len(runes)-tail:])
}

func (s *Service) generateTitle(ctx context.Context, userID string, model models.GetResponse, provider sqlc.Provider, userQuery string) (string, error) {
	userSnippet := boundTitleInput(strings.TrimSpace(userQuery), model.Config.ContextBudgetMaxTokens())
	if userSnippet == "" {
		return "", nil
	}

	text, err := s.generateWithTitleModel(ctx, "agent.title", userID, model, provider, titleGenerationPrompt+userSnippet)
	if err != nil {
		return "", errs.Wrap(err, "generate title")
	}

	title := strings.TrimSpace(text)
	title = strings.Trim(title, "\"'`")
	title = strings.TrimSpace(title)
	return title, nil
}

// generateWithTitleModel runs one short, non-streaming completion on the
// account's title model: the cheap auxiliary model behind session titles and
// starter prompts. The output budget and timeout are the title's, which is
// sized for reasoning models answering briefly (see titleGenerateMaxTokens).
// userID resolves OAuth-backed provider credentials; scope names the call in
// retry logs.
func (s *Service) generateWithTitleModel(ctx context.Context, scope, userID string, model models.GetResponse, provider sqlc.Provider, prompt string) (string, error) {
	authService := providers.NewService(nil, s.queries, "")
	authCtx := oauthctx.WithUserID(ctx, userID)
	creds, err := authService.ResolveModelCredentials(authCtx, provider)
	if err != nil {
		return "", errs.Wrap(err, "resolve provider credentials")
	}

	modelCfg := models.SDKModelConfig{
		ModelID:               model.ModelID,
		ClientType:            provider.ClientType,
		APIKey:                creds.APIKey,
		CodexAccountID:        creds.CodexAccountID,
		BaseURL:               providers.ProviderConfigString(provider, "base_url"),
		ChatCompletionsCompat: providers.ProviderConfigString(provider, models.ChatCompletionsCompatConfigKey),
	}
	sdkModel := models.NewSDKChatModel(modelCfg)

	genCtx, cancel := context.WithTimeout(ctx, titleGenerateTimeout)
	defer cancel()

	cacheTTL := providers.ProviderConfigString(provider, "prompt_cache_ttl")
	system, messages, _ := models.ApplyPromptCache(
		sdkModel, cacheTTL, "", []sdk.Message{sdk.UserMessage(prompt)}, nil,
	)

	maxTokens := titleGenerateMaxTokens
	request := sdk.Request{
		System:    system,
		Messages:  messages,
		MaxTokens: &maxTokens,
	}
	result, err := modelretry.Do(genCtx, s.logger, scope, modelretry.Config{}, modelretry.Retryable,
		func(ctx context.Context) (sdk.ModelResult, error) { return sdkModel.Generate(ctx, request) })
	if err != nil {
		return "", errs.WrapDependency(err, "generate")
	}
	return result.Text, nil
}

func (s *Service) publishSessionTitleUpdated(botID, sessionID, title string) {
	if s.eventPublisher == nil {
		return
	}
	data, err := json.Marshal(map[string]string{
		"session_id": sessionID,
		"title":      title,
	})
	if err != nil {
		return
	}
	s.eventPublisher.Publish(messageevent.Event{
		Type:  messageevent.EventTypeSessionTitleUpdated,
		BotID: botID,
		Data:  data,
	})
}

func truncate(s string, maxChars int) string {
	runes := []rune(s)
	if len(runes) <= maxChars {
		return s
	}
	return string(runes[:maxChars])
}

// fallbackTitleMaxRunes caps the prompt-derived fallback title. Mirrors the
// frontend provisionalSessionTitle so the value the client shows optimistically
// matches what the server persists (no flicker when the SSE lands).
const fallbackTitleMaxRunes = 50

// stripMarkdown removes structural markdown so a prompt-derived title reads as
// clean prose: fenced/inline code, images, links, heading/list/blockquote
// markers, emphasis, and table pipes. Mirrors the frontend stripMarkdown used by
// provisionalSessionTitle — keep them in lockstep so the persisted fallback
// equals the optimistic client display.
var (
	fallbackReFencedCode = regexp.MustCompile("(?s)```.*?```")
	fallbackReInlineCode = regexp.MustCompile("`([^`]+)`")
	fallbackReImage      = regexp.MustCompile(`!\[([^\]]*)\]\([^)]*\)`)
	fallbackReLink       = regexp.MustCompile(`\[([^\]]+)\]\([^)]*\)`)
	fallbackReHeading    = regexp.MustCompile(`(?m)^\s{0,3}#{1,6}\s+`)
	fallbackReBlockquote = regexp.MustCompile(`(?m)^\s*>+\s?`)
	fallbackReListUl     = regexp.MustCompile(`(?m)^\s*[-*+]\s+`)
	fallbackReListOl     = regexp.MustCompile(`(?m)^\s*\d+\.\s+`)
	fallbackReEmphasis   = regexp.MustCompile(`(\*\*|\*|__|~~)`)
	fallbackReTablePipe  = regexp.MustCompile(`\|`)
	fallbackReWhitespace = regexp.MustCompile(`\s+`)
)

func stripMarkdown(md string) string {
	md = fallbackReFencedCode.ReplaceAllString(md, " ")
	md = fallbackReInlineCode.ReplaceAllString(md, "$1")
	md = fallbackReImage.ReplaceAllString(md, "$1")
	md = fallbackReLink.ReplaceAllString(md, "$1")
	md = fallbackReHeading.ReplaceAllString(md, "")
	md = fallbackReBlockquote.ReplaceAllString(md, "")
	md = fallbackReListUl.ReplaceAllString(md, "")
	md = fallbackReListOl.ReplaceAllString(md, "")
	md = fallbackReEmphasis.ReplaceAllString(md, "")
	md = fallbackReTablePipe.ReplaceAllString(md, " ")
	return md
}

// fallbackSessionTitle derives a one-line sidebar title from a user's first
// message: strip markdown across the whole prompt (so a complete code fence is
// dropped, not just its opening line), take the first remaining line, collapse
// whitespace, and cap at fallbackTitleMaxRunes with an ellipsis. Returns "" when
// there is no usable text.
func fallbackSessionTitle(userQuery string) string {
	stripped := strings.TrimSpace(stripMarkdown(userQuery))
	if stripped == "" {
		return ""
	}
	firstLine := strings.SplitN(stripped, "\n", 2)[0]
	firstLine = strings.TrimSpace(fallbackReWhitespace.ReplaceAllString(firstLine, " "))
	if firstLine == "" {
		return ""
	}
	if truncated := truncate(firstLine, fallbackTitleMaxRunes); truncated != firstLine {
		return truncated + "…"
	}
	return firstLine
}
