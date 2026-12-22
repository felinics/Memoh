const GRAPHEME_SEGMENTER = new Intl.Segmenter(undefined, { granularity: 'grapheme' });

// Balanced annotation enclosures: (), [], {}, <>, fullwidth (), and lenticular [].
const ENCLOSURE_CLOSERS = new Map<string, string>([
  ['(', ')'],
  ['[', ']'],
  ['{', '}'],
  ['<', '>'],
  ['\uFF08', '\uFF09'],
  ['\u3010', '\u3011'],
]);

const ENCLOSURE_BRACKET_RE = /[()[\]{}<>\uFF08\uFF09\u3010\u3011]/g;
const INVISIBLE_FORMAT_RE = /[\u00AD\u200B\u200E\u200F\u202A-\u202E\u2060\u2066-\u2069\uFEFF]/g;
const TRAILING_ZWJ_RE = /\u200D+$/;

const ALNUM_RE = /[\p{L}\p{N}]/u;
const LEADING_NON_ALNUM_RE = /^[^\p{L}\p{N}]+/u;
const EMAIL_RE = /^[^\s@]+@\S*$/;
const EMAIL_SPLIT_RE = /[._/+-]+/;
const WHITESPACE_RE = /\s+/;
const NAME_SPLIT_RE = /[\s_/]+/;
const HYPHEN_SPLIT_RE = /-+/;
const PHONE_LIKE_RE = /^\+?[\d\s().-]{7,}$/;
const NON_DIGIT_RE = /\D/g;
const KEYCAP_EMOJI_RE = /[0-9#*]\uFE0F?\u20E3/g;
const EMOJI_RE = /\p{Extended_Pictographic}|\p{Regional_Indicator}|[0-9#*]\uFE0F?\u20E3/u;

// Fail-closed allowlist of non-joining scripts and decimal digits that pair cleanly as two-grapheme initials.
const PAIRABLE_INITIAL_RE =
  /^[\p{Script=Latin}\p{Script=Cyrillic}\p{Script=Greek}\p{Script=Hebrew}\p{Script=Armenian}\p{Script=Georgian}\p{Nd}]/u;

function firstGrapheme(value: string): string {
  const result = GRAPHEME_SEGMENTER.segment(value)[Symbol.iterator]().next();
  return result.done ? '' : result.value.segment;
}

function isPhoneLike(value: string): boolean {
  return PHONE_LIKE_RE.test(value) && value.replace(NON_DIGIT_RE, '').length >= 7;
}

function firstEmojiGrapheme(value: string): string {
  for (const { segment } of GRAPHEME_SEGMENTER.segment(value)) {
    if (EMOJI_RE.test(segment)) {
      return segment;
    }
  }
  return '';
}

function stripBalancedEnclosures(input: string): string {
  const stack: Array<{ close: string; start: number }> = [];
  const spans: Array<[number, number]> = [];

  for (let i = 0; i < input.length; i++) {
    const ch = input[i];
    if (!ch) continue;
    const closer = ENCLOSURE_CLOSERS.get(ch);
    if (closer !== undefined) {
      stack.push({ close: closer, start: i });
      continue;
    }
    const top = stack.at(-1);
    if (top && ch === top.close) {
      stack.pop();
      while (spans.length > 0) {
        const last = spans.at(-1);
        if (last && last[0] > top.start) {
          spans.pop();
        } else {
          break;
        }
      }
      spans.push([top.start, i]);
    }
  }

  if (spans.length === 0) {
    return input;
  }

  const merged: Array<[number, number]> = [];
  for (const [start, end] of spans) {
    const prev = merged.at(-1);
    if (prev && prev[1] + 1 === start) {
      prev[1] = end;
    } else {
      merged.push([start, end]);
    }
  }

  let out = '';
  let cursor = 0;
  for (const [start, end] of merged) {
    out += input.slice(cursor, start);
    const touchesAt = input[start - 1] === '@' || input[end + 1] === '@';
    if (!touchesAt) {
      out += ' ';
    }
    cursor = end + 1;
  }
  out += input.slice(cursor);
  return out.trim();
}

function parseEmail(email: string): { rawTokens: string[]; emojiFallbackSource: string } {
  const localPart = email.slice(0, email.indexOf('@'));
  const plusIdx = localPart.indexOf('+');
  const localBase = plusIdx > 0 ? localPart.slice(0, plusIdx) : plusIdx === 0 ? localPart.slice(1) : localPart;
  return {
    rawTokens: localBase.replace(KEYCAP_EMOJI_RE, ' ').split(EMAIL_SPLIT_RE),
    emojiFallbackSource: localBase,
  };
}

/**
 * Extracts 1-2 display-safe avatar initials from a user name, tenant name,
 * slug, or email address. Returns an empty string when no suitable initial or
 * emoji fallback exists so callers can render a placeholder or icon.
 */
export function getAvatarInitials(name?: string | null): string {
  const trimmed = name?.normalize('NFC').replace(INVISIBLE_FORMAT_RE, '').trim() ?? '';
  if (!trimmed) {
    return '';
  }

  const withoutEnclosures = stripBalancedEnclosures(trimmed);
  const cleaned =
    ALNUM_RE.test(withoutEnclosures) || EMOJI_RE.test(withoutEnclosures)
      ? withoutEnclosures
      : trimmed.replace(ENCLOSURE_BRACKET_RE, ' ').trim();

  let rawTokens: string[];
  let emojiFallbackSource: string;

  if (EMAIL_RE.test(cleaned)) {
    ({ rawTokens, emojiFallbackSource } = parseEmail(cleaned));
  } else {
    if (isPhoneLike(cleaned) || isPhoneLike(trimmed)) {
      return '';
    }
    const wsParts = cleaned.split(WHITESPACE_RE).filter(Boolean);
    const emailCandidates = wsParts.filter(
      (part) => EMAIL_RE.test(part) || ALNUM_RE.test(part.replace(KEYCAP_EMOJI_RE, '')),
    );
    const singleEmailCandidate = emailCandidates.length === 1 ? emailCandidates.at(0) : undefined;

    if (singleEmailCandidate && EMAIL_RE.test(singleEmailCandidate)) {
      ({ rawTokens, emojiFallbackSource } = parseEmail(singleEmailCandidate));
    } else {
      const parts = cleaned
        .replace(KEYCAP_EMOJI_RE, ' ')
        .split(NAME_SPLIT_RE)
        .filter((part) => ALNUM_RE.test(part));
      const singlePart = parts.length === 1 ? parts.at(0) : undefined;
      rawTokens = singlePart?.includes('-') ? singlePart.split(HYPHEN_SPLIT_RE) : parts;
      emojiFallbackSource = cleaned;
    }
  }

  const tokens = rawTokens
    .map((token) => token.replace(LEADING_NON_ALNUM_RE, ''))
    .filter((token) => ALNUM_RE.test(token));

  const firstToken = tokens.at(0);
  if (!firstToken) {
    return firstEmojiGrapheme(emojiFallbackSource);
  }

  const firstRaw = firstGrapheme(firstToken).replace(TRAILING_ZWJ_RE, '');
  if (!firstRaw) {
    return '';
  }
  if (!PAIRABLE_INITIAL_RE.test(firstRaw)) {
    return firstRaw;
  }

  const first = firstGrapheme(firstRaw.toUpperCase());

  if (tokens.length >= 2) {
    const lastToken = tokens.at(-1);
    const lastRaw = lastToken ? firstGrapheme(lastToken).replace(TRAILING_ZWJ_RE, '') : '';
    if (lastRaw && PAIRABLE_INITIAL_RE.test(lastRaw)) {
      return first + firstGrapheme(lastRaw.toUpperCase());
    }
  }

  return first;
}
