#!/usr/bin/env node
//MISE description="Fetch the latest 6-digit Email OTP from local Mailpit for an optional recipient email (RAW=1, NO_CLIP=1)"
import { printCode } from "../../lib/clipboard.mjs";
import { ports } from "../../lib/stack.mjs";

const base = `http://127.0.0.1:${ports.mailpitHttp}`;
const filter = (process.argv[2] || process.env.EMAIL || "").trim().toLowerCase();

async function latestOtp() {
  let res;
  try {
    res = await fetch(`${base}/api/v1/messages?limit=50`);
  } catch (err) {
    throw new Error(`cannot reach Mailpit at ${base} (start local stack with "mise run up"): ${err.message}`);
  }
  if (!res.ok) throw new Error(`Mailpit returned HTTP ${res.status} at ${base}`);
  const { messages } = await res.json();
  for (const msg of messages || []) {
    const recipients = (msg.To || []).map((r) => (r.Address || "").toLowerCase());
    if (filter && !recipients.includes(filter)) continue;
    const detailRes = await fetch(`${base}/api/v1/message/${encodeURIComponent(msg.ID)}`);
    if (!detailRes.ok) continue;
    const detail = await detailRes.json();
    const subject = String(detail.Subject || msg.Subject || "");
    const text = String(detail.Text || "").trim() || String(detail.HTML || "").replace(/<[^>]+>/g, " ");
    const match = subject.match(/\b(\d{6})\b/) || text.match(/\b(\d{6})\b/);
    if (match) return { code: match[1], to: recipients[0] || filter || "unknown", subject };
  }
  throw new Error(`no 6-digit OTP email found in Mailpit${filter ? ` for ${filter}` : ""} (${base})`);
}

try {
  const otp = await latestOtp();
  printCode("Email OTP", otp.code, `to: ${otp.to} · ${otp.subject}`);
} catch (err) {
  console.error(`dev:otp: ${err.message}`);
  process.exitCode = 1;
}
