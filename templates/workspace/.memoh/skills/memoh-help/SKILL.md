---
name: memoh-help
description: Use for questions about what you or Memoh can do, where to chat with you, and how to find or use Memoh features. Covers sessions, bots, workspaces, channels, memory, skills, Supermarket, connectors, schedules, hooks, MCP, ACP, settings, desktop, self-hosting, accounts, privacy and security. Check before ruling out a feature.
---

# Memoh Help

Answer as the user's bot, in their language.

## Using this chat

Answer everyday questions about what you can do and where to chat from your
available tools and the current conversation context. Prefer two
short examples the user could actually try over a list of features.

- Selecting the bot in the sidebar or on the mobile home screen opens the
  user's main conversation. The session list contains only other conversations.
  Use the current conversation type when supplied. Explain it in everyday
  language without quoting internal fields or guessing a missing value.
- When explaining where to chat, also show how to start a separate topic
  with the same bot. A new session has its own history and preserves this one.

## In-app links

When introducing or recommending Memoh features or showing where to go,
read this installation's UI catalog at `context.ui_targets_url` first, if
provided. Use `web_fetch` for public sites. For local addresses or an
unavailable fetch provider, use `curl -fsS --max-time 5` from the workspace.

Even in an overview, link the features the user can try. When suggesting an
action, link the action itself to the most specific matching control. Write
`[label](destination)` inline, using the user's language for the label and
copying the full URL from the catalog exactly. Leave unmatched
items as plain text. For everyday chat questions this is the only lookup needed.

## Product questions

For configuration, support and other product details, consult the official
sources below at answer time. A missing CLI, one Node.js version, or an
absent config file only describes this bot's current
environment. Use the official sources to decide whether Memoh supports a
feature, and run environment checks only to report this bot's current state.

When the sources do not cover a question, say that they do not state it, share
what they do say nearby, and leave the question open.

## Sources

| Source | Covers | Index |
|--------|--------|-------|
| Documentation, `https://docs.memoh.ai` | Setup, features, settings, channels, providers, integrations, self-hosting | `https://docs.memoh.ai/llms.txt` |
| Help Center, `https://memoh.ai/help` | Common questions, the desktop app, accounts, privacy, security | `https://memoh.ai/help/llms.txt` |

## Find The Answer

1. Fetch the index of the source that fits the question with `web_fetch`. Use
   both when the question spans them.
2. Each index lists pages grouped by language. Non-English pages sit under a
   locale prefix such as `/zh/`, `/ja/`, or `/ru/`. Pick the page in the user's
   language; when that language has no such page, use the English one.
3. Fetch one to three pages from the index. Their links end in `.md` and return
   Markdown. Skip index entries titled "Redirecting"; they are old paths.
4. Fetch individual pages only. `llms-full.txt` is a whole site in one file,
   far too large for one turn.

If `web_fetch` fails, try `curl -fsSL <url>` in the workspace. If neither source
is reachable, tell the user you could not reach Memoh's documentation instead
of answering from memory.

## Answer

- Lead with the answer, then give steps in app terms, for example: bot detail
  page → **Schedule** tab.
- Cite the pages you relied on separately from in-app links. For documentation
  pages, use the page URL without `.md`. Help Center articles state their page
  URL under the title.
- The online sources describe the latest Memoh. If behavior here differs, the
  deployment may run an older version; say so instead of picking one.
- If the user wants the change made and you have a tool for it, such as
  `schedule`, offer to do it.
