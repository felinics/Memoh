import { describe, expect, it } from 'vitest';
import { getAvatarInitials } from './avatarInitials';

// Han fixtures use Unicode escapes to keep OSS source files free of literal Han code points.
const HAN_ZHANG = '\u5F20';
const HAN_ZHANG_SAN = '\u5F20\u4E09';
const HAN_ZHANG_SAN_FENG = '\u5F20\u4E09\u4E30';
const HAN_LIN = '\u6797';
const HAN_LIN_MING = '\u6797\u660E';
const HAN_STAR_TECH = '\u661F\u8FB0\u79D1\u6280';
const HAN_STAR = '\u661F';
const JA_YAMADA_TARO = '\u5C71\u7530 \u592A\u90CE';
const JA_YAMA = '\u5C71';
const JA_KUDO_SHINICHI = '\u5DE5\u85E4\u65B0\u4E00';
const JA_KU = '\u5DE5';
const FULLWIDTH_ENCLOSED_TEST = '\uFF08\u6D4B\u8BD5\uFF09';
const HAN_TEST_FIRST = '\u6D4B';
const FULLWIDTH_ANNOTATION = '\u5F20\u4E09\uFF08\u7BA1\u7406\u5458\uFF09';

describe('getAvatarInitials', () => {
  describe('emails', () => {
    it.each([
      ['b@b.com', 'B'],
      ['alice@example.com', 'A'],
      ['john.doe@example.com', 'JD'],
      ['first_last@example.com', 'FL'],
      ['a-b@example.com', 'AB'],
      ['user+tag@example.com', 'U'],
      ['john.doe+work@example.com', 'JD'],
      ['+tag@example.com', 'T'],
      ['123@example.com', '1'],
      ['...@example.com', ''],
      ['🚀@example.com', '🚀'],
      ['...+🚀@example.com', ''],
      ['🚀+tag@example.com', '🚀'],
      ['+🚀@example.com', '🚀'],
      ['1️⃣@example.com', '1️⃣'],
      ['a@@b.com', 'A'],
      ['alice@', 'A'],
      ['.a@x.com', 'A'],
      ['a..b@x.com', 'AB'],
      ['alice(work)@example.com', 'A'],
      ['alice@(comment)example.com', 'A'],
      ['"" <alice@my-domain.com>', 'A'],
      ['"" <...@example.com>', ''],
      ['"" <🚀@example.com>', '🚀'],
      ['"" <john.doe@example.com>', 'JD'],
      ['"" <first_last@example.com>', 'FL'],
      ['🚀 <alice@my-domain.com>', '🚀'],
    ])('extracts %s -> %s', (input, expected) => {
      expect(getAvatarInitials(input)).toBe(expected);
    });
  });

  describe('handles, enclosures, and punctuation', () => {
    it.each([
      ['@alice', 'A'],
      ['Alice @ Acme', 'AA'],
      ['(Admin)', 'A'],
      ['((Admin))', 'A'],
      ['[Bot]', 'B'],
      ['John (Contractor) Doe', 'JD'],
      ['Jane (Senior (Eng) Lead)', 'J'],
      ['[Bot] Release Manager', 'RM'],
      ['Jane Doe <j@x.com>', 'JD'],
      ['"Jane Doe" <j@x.com>', 'JD'],
      ['<b@b.com>', 'B'],
      ['a (b', 'AB'],
      ['"Jane" Doe', 'JD'],
      ["O'Connor", 'O'],
      ['Alice - Admin', 'AA'],
      ['🚀 (Bot)', '🚀'],
      [FULLWIDTH_ENCLOSED_TEST, HAN_TEST_FIRST],
      [FULLWIDTH_ANNOTATION, HAN_ZHANG],
    ])('extracts %s -> %s', (input, expected) => {
      expect(getAvatarInitials(input)).toBe(expected);
    });

    it('handles large unmatched bracket runs in linear time', () => {
      const start = performance.now();
      expect(getAvatarInitials('('.repeat(50_000))).toBe('');
      expect(getAvatarInitials('['.repeat(50_000) + 'a')).toBe('A');
      expect(getAvatarInitials('<'.repeat(50_000) + 'a')).toBe('A');
      expect(performance.now() - start).toBeLessThan(200);
    });
  });

  describe('multi-word names and slugs', () => {
    it.each([
      ['Ada Byron Lovelace', 'AL'],
      ['Jean-Luc Picard', 'JP'],
      ['Mary Watson-Parker', 'MW'],
      ['acme-corp', 'AC'],
      ['Anne-Marie', 'AM'],
      ['Alice', 'A'],
    ])('extracts %s -> %s', (input, expected) => {
      expect(getAvatarInitials(input)).toBe(expected);
    });
  });

  describe('non-Latin scripts and mixed scripts', () => {
    it.each([
      [HAN_ZHANG_SAN, HAN_ZHANG],
      [HAN_ZHANG_SAN_FENG, HAN_ZHANG],
      [HAN_LIN_MING, HAN_LIN],
      [HAN_STAR_TECH, HAN_STAR],
      [JA_YAMADA_TARO, JA_YAMA],
      [JA_KUDO_SHINICHI, JA_KU],
      ['김철수', '김'],
      ['محمد أحمد', 'م'],
      ['דוד לוי', 'דל'],
      ['שָׁלוֹם', 'שָׁ'],
      ['Иван Петров', 'ИП'],
      ['Νίκος Παπαδόπουλος', 'ΝΠ'],
      ['Արամ Խաչատրյան', 'ԱԽ'],
      ['გიორგი ბერიძე', 'ᲒᲑ'],
      ['अमित कुमार', 'अ'],
      ['हिन्दी', 'हि'],
      ['สมชาย ใจดี', 'ส'],
      ['བོད་ཡིག ལྷ་ས', 'བོ'],
      [`Alice ${HAN_ZHANG}`, 'A'],
      [`${HAN_ZHANG} Alice`, HAN_ZHANG],
      ['Alice محمد', 'A'],
      ['محمد Alice', 'م'],
    ])('extracts %s -> %s', (input, expected) => {
      expect(getAvatarInitials(input)).toBe(expected);
    });
  });

  describe('graphemes, uppercase expansion, format chars, and emoji', () => {
    it.each([
      ['e\u0301lodie', '\u00C9'],
      ['x\u0301 y\u0301', 'X\u0301\u00DD'],
      ['ß', 'S'],
      ['Alice ßeta', 'AS'],
      ['ßeta Test', 'ST'],
      ['ßeta ßar', 'SS'],
      ['ﬃle', 'F'],
      ['ﬁle name', 'FN'],
      ['a\u200Db', 'A'],
      ['🚀 Launch', 'L'],
      ['🚀 Launch Pad', 'LP'],
      ['Jane ✨', 'J'],
      ['🚀Launch', 'L'],
      ['🚀', '🚀'],
      ['👨‍👩‍👧‍👦', '👨‍👩‍👧‍👦'],
      ['🇺🇸', '🇺🇸'],
      ['👋🏽', '👋🏽'],
      ['1️⃣ Launch', 'L'],
      ['Launch 1️⃣', 'L'],
      ['1️⃣ 2️⃣', '1️⃣'],
      ['1️⃣Launch', 'L'],
      ['#️⃣', '#️⃣'],
      ['*️⃣', '*️⃣'],
    ])('extracts %s -> %s', (input, expected) => {
      expect(getAvatarInitials(input)).toBe(expected);
    });
  });

  describe('numbers, phones, invisible chars, and empty inputs', () => {
    it.each([
      ['3M', '3'],
      ['99 Ranch', '9R'],
      ['404', '4'],
      ['+1 (555) 123-4567', ''],
      ['13800138000', ''],
      ['\u200B13800138000', ''],
      ['13800138000\u200B', ''],
      ['\u202A+1 (555) 123-4567\u202C', ''],
      ['\u200E+1 555-123-4567', ''],
      ['\uFEFF', ''],
      ['---', ''],
      ['...', ''],
      ['@@@', ''],
      ['', ''],
      ['   ', ''],
      [null, ''],
      [undefined, ''],
    ])('extracts %s -> %s', (input, expected) => {
      expect(getAvatarInitials(input)).toBe(expected);
    });
  });
});
