#!/usr/bin/env bash
#MISE description="Fetch the latest 6-digit Email OTP from local Mailpit for an optional recipient email (RAW=1, NO_CLIP=1)"
set -euo pipefail

email_filter="${1:-${EMAIL:-}}"
mailpit_url="http://127.0.0.1:${DEV_MAILPIT_HTTP_PORT:-18025}"

payload="$(
  MAILPIT_URL="${mailpit_url}" EMAIL_FILTER="${email_filter}" node <<'EOF'
const base = process.env.MAILPIT_URL;
const filter = (process.env.EMAIL_FILTER || "").trim().toLowerCase();
(async () => {
  let res;
  try {
    res = await fetch(`${base}/api/v1/messages?limit=50`);
  } catch (err) {
    console.error(`dev:otp: cannot reach Mailpit at ${base} (start local stack with "mise run up"): ${err.message}`);
    process.exit(1);
  }
  if (!res.ok) {
    console.error(`dev:otp: Mailpit returned HTTP ${res.status} at ${base}`);
    process.exit(1);
  }
  const list = await res.json();
  const messages = Array.isArray(list.messages) ? list.messages : [];
  for (const msg of messages) {
    const recipients = (msg.To || []).map((r) => (r.Address || "").toLowerCase());
    if (filter && !recipients.includes(filter)) continue;
    const detailRes = await fetch(`${base}/api/v1/message/${encodeURIComponent(msg.ID)}`);
    if (!detailRes.ok) continue;
    const detail = await detailRes.json();
    const subject = String(detail.Subject || msg.Subject || "");
    const text = String(detail.Text || "").trim() || String(detail.HTML || "").replace(/<[^>]+>/g, " ");
    const match = subject.match(/\b(\d{6})\b/) || text.match(/\b(\d{6})\b/);
    if (match) {
      process.stdout.write(JSON.stringify({
        code: match[1],
        to: recipients[0] || filter || "unknown",
        subject,
      }));
      return;
    }
  }
  const scope = filter ? ` for ${filter}` : "";
  console.error(`dev:otp: no 6-digit OTP email found in Mailpit${scope} (${base})`);
  process.exit(1);
})();
EOF
)"

code="$(printf '%s' "${payload}" | node -e 'const d = JSON.parse(require("node:fs").readFileSync(0, "utf8")); process.stdout.write(d.code);')"
to_addr="$(printf '%s' "${payload}" | node -e 'const d = JSON.parse(require("node:fs").readFileSync(0, "utf8")); process.stdout.write(d.to);')"
subject="$(printf '%s' "${payload}" | node -e 'const d = JSON.parse(require("node:fs").readFileSync(0, "utf8")); process.stdout.write(d.subject);')"

if [ "${RAW:-0}" = "1" ]; then
  printf '%s\n' "${code}"
  exit 0
fi

copied=""
if [ "${NO_CLIP:-0}" != "1" ]; then
  if command -v pbcopy >/dev/null 2>&1; then
    printf '%s' "${code}" | pbcopy
    copied=" · copied to clipboard"
  elif command -v wl-copy >/dev/null 2>&1; then
    printf '%s' "${code}" | wl-copy
    copied=" · copied to clipboard"
  elif command -v xclip >/dev/null 2>&1; then
    printf '%s' "${code}" | xclip -selection clipboard
    copied=" · copied to clipboard"
  elif command -v xsel >/dev/null 2>&1; then
    printf '%s' "${code}" | xsel --clipboard --input
    copied=" · copied to clipboard"
  fi
fi

printf 'Email OTP: %s  (to: %s · %s%s)\n' "${code}" "${to_addr}" "${subject}" "${copied}"
