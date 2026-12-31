// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Look-alike callsigns, compared on a skeleton.
//
// The rules in callsign_rules.go refuse invisible characters, mixed Latin
// with Cyrillic or Greek, and agency labels. A new callsign must also not
// look the same as a name that deserves protection: an account's login
// name in its agency or a mutual-aid partner, or a callsign online there
// under another account. Remembered names of units that are offline are
// not protected (one JOIN must not block a name for weeks), and nothing is
// refused that an honest unit would write:
//
//   - plain ASCII letters and digits are never confusable with each other:
//     "L1" and "11", "O1" and "01", "Tanker 1" and "Tanker l" are
//     different names (only letter case is folded);
//   - a name in another script (Cyrillic, Greek, ...) is usable unless an
//     identical-looking Latin name is protected; only letters that look the
//     same in that letter case are mapped (Cyrillic "С" to "C", but not
//     "м" to "m"), so "Сом" is not "Com";
//   - compatibility forms are folded by hand (full-width, mathematical,
//     circled, super- and subscript, small capitals, letterlike symbols,
//     Roman numerals, ligatures), an accent written as a separate
//     combining mark is composed with its letter (e + U+0301 is é), other
//     combining marks and invisible, format, unassigned and private-use
//     characters are dropped, dash and space variants become "-" and " ",
//     and runs of spaces one;
//   - against an account's login name only, also a trailing " (label)" /
//     " [label]" and trailing dots: "unit1 (Dispatch)" poses as that
//     account, while "Medic 9 (Reserve)" beside a unit online as "MEDIC 9",
//     or "Chief." beside "Chief", are other units' honest names.
//
// A name the caller owns (its account's login name, a callsign its account
// has online) is never refused for this. A name remembered in the
// last-channel list from before these rules is checked against account
// login names only, so the unit that used it keeps it.

import (
	"strings"
	"unicode"
)

// lookalikeMap: characters of other scripts (and Latin compatibility
// forms) that look the same as a Latin letter or digit in the SAME letter
// case, and what they look like. Applied before case folding.
var lookalikeMap = map[rune]string{
	// Cyrillic capitals and small letters that look the same as Latin.
	'А': "A", 'В': "B", 'Е': "E", 'К': "K", 'М': "M", 'Н': "H", 'О': "O", 'Р': "P", 'С': "C",
	'Т': "T", 'Х': "X", 'Ѕ': "S", 'І': "I", 'Ј': "J", 'Ү': "Y", 'Ԛ': "Q", 'Ԝ': "W", 'Ӏ': "I", 'Ѵ': "V",
	'а': "a", 'е': "e", 'о': "o", 'р': "p", 'с': "c", 'у': "y", 'х': "x", 'ѕ': "s", 'і': "i",
	'ј': "j", 'ԁ': "d", 'ԛ': "q", 'ԝ': "w", 'һ': "h", 'ӏ': "l", 'ѵ': "v", 'ё': "ë", 'ї': "ï",
	// Greek capitals; small letters only where they look the same.
	'Α': "A", 'Β': "B", 'Ε': "E", 'Ζ': "Z", 'Η': "H", 'Ι': "I", 'Κ': "K", 'Μ': "M", 'Ν': "N",
	'Ο': "O", 'Ρ': "P", 'Τ': "T", 'Υ': "Y", 'Χ': "X", 'ο': "o", 'ϲ': "c", 'ϳ': "j", 'Ϲ': "C",
	// Armenian, Lisu
	'Օ': "O", 'օ': "o", 'ս': "u", 'հ': "h", 'ո': "n", 'զ': "q",
	'ꓮ': "A", 'ꓐ': "B", 'ꓚ': "C", 'ꓓ': "D", 'ꓰ': "E", 'ꓝ': "F", 'ꓖ': "G", 'ꓧ': "H", 'ꓲ': "I",
	'ꓙ': "J", 'ꓗ': "K", 'ꓡ': "L", 'ꓟ': "M", 'ꓠ': "N", 'ꓳ': "O", 'ꓑ': "P", 'ꓣ': "R", 'ꓢ': "S",
	'ꓔ': "T", 'ꓴ': "U", 'ꓦ': "V", 'ꓪ': "W", 'ꓫ': "X", 'ꓬ': "Y", 'ꓜ': "Z",
	// Cherokee capitals (small letters are folded to these first)
	'Ꭰ': "D", 'Ꭱ': "R", 'Ꭲ': "T", 'Ꭵ': "i", 'Ꭹ': "y", 'Ꭺ': "A", 'Ꭻ': "J", 'Ꭼ': "E",
	'Ꮃ': "W", 'Ꮇ': "M", 'Ꮋ': "H", 'Ꮍ': "y", 'Ꮐ': "G", 'Ꮒ': "h", 'Ꮓ': "Z", 'Ꮞ': "4",
	'Ꮟ': "b", 'Ꮢ': "R", 'Ꮤ': "W", 'Ꮩ': "V", 'Ꮪ': "S", 'Ꮮ': "L", 'Ꮯ': "C", 'Ꮲ': "P",
	'Ꮶ': "K", 'Ꮷ': "J", 'Ᏼ': "B", 'Ꮜ': "U", 'Ꮖ': "I", 'Ꮻ': "O", 'Ꮡ': "S",
	// Latin variants, small capitals, click letters
	'ɑ': "a", 'ɡ': "g", 'ı': "i", 'ȷ': "j", 'ɩ': "i", 'ǀ': "l", 'ǃ': "!",
	'ᴀ': "A", 'ʙ': "B", 'ᴄ': "C", 'ᴅ': "D", 'ᴇ': "E", 'ꜰ': "F", 'ɢ': "G", 'ʜ': "H", 'ɪ': "I",
	'ᴊ': "J", 'ᴋ': "K", 'ʟ': "L", 'ᴍ': "M", 'ɴ': "N", 'ᴏ': "O", 'ᴘ': "P", 'ʀ': "R", 'ꜱ': "S",
	'ᴛ': "T", 'ᴜ': "U", 'ᴠ': "V", 'ᴡ': "W", 'ʏ': "Y", 'ᴢ': "Z",
	// Letterlike symbols
	'ℯ': "e", 'ℓ': "l", 'ℊ': "g", 'ℎ': "h", 'ℴ': "o", 'ℂ': "C", 'ℍ': "H", 'ℕ': "N", 'ℙ': "P",
	'ℚ': "Q", 'ℝ': "R", 'ℤ': "Z", 'ℬ': "B", 'ℰ': "E", 'ℱ': "F", 'ℋ': "H", 'ℐ': "I", 'ℒ': "L",
	'ℳ': "M", 'ℛ': "R", 'ℭ': "C", 'ℌ': "H", 'ℑ': "I", 'ℜ': "R", 'ℨ': "Z", 'K': "K", 'Å': "Å",
	'ⅅ': "D", 'ⅆ': "d", 'ⅇ': "e", 'ⅈ': "i", 'ⅉ': "j",
	// Roman numerals
	'Ⅰ': "I", 'Ⅱ': "II", 'Ⅲ': "III", 'Ⅳ': "IV", 'Ⅴ': "V", 'Ⅵ': "VI", 'Ⅶ': "VII", 'Ⅷ': "VIII",
	'Ⅸ': "IX", 'Ⅹ': "X", 'Ⅺ': "XI", 'Ⅻ': "XII", 'Ⅼ': "L", 'Ⅽ': "C", 'Ⅾ': "D", 'Ⅿ': "M",
	'ⅰ': "i", 'ⅱ': "ii", 'ⅲ': "iii", 'ⅳ': "iv", 'ⅴ': "v", 'ⅵ': "vi", 'ⅶ': "vii", 'ⅷ': "viii",
	'ⅸ': "ix", 'ⅹ': "x", 'ⅺ': "xi", 'ⅻ': "xii", 'ⅼ': "l", 'ⅽ': "c", 'ⅾ': "d", 'ⅿ': "m",
	// Ligatures
	'ﬀ': "ff", 'ﬁ': "fi", 'ﬂ': "fl", 'ﬃ': "ffi", 'ﬄ': "ffl", 'ﬅ': "st", 'ﬆ': "st", 'Ĳ': "IJ", 'ĳ': "ij",
	// Super- and subscript digits and letters
	'⁰': "0", '¹': "1", '²': "2", '³': "3", '⁴': "4", '⁵': "5", '⁶': "6", '⁷': "7", '⁸': "8", '⁹': "9",
	'₀': "0", '₁': "1", '₂': "2", '₃': "3", '₄': "4", '₅': "5", '₆': "6", '₇': "7", '₈': "8", '₉': "9",
	'ⁱ': "i", 'ⁿ': "n", 'ₐ': "a", 'ₑ': "e", 'ₒ': "o", 'ₓ': "x",
	// Dashes and minus signs
	'‐': "-", '‑': "-", '‒': "-", '–': "-", '—': "-", '―': "-", '−': "-", '﹣': "-", '－': "-",
	'﹘': "-", '⁃': "-", '֊': "-", '⸺': "-", '⸻': "-", '᠆': "-",
}

// composeMarks: an accent written as a combining mark after a letter, and
// the precomposed letter it makes ("e\u0301" is "é").
var composeMarks = map[rune][2]string{
	0x0300: {"AEIOUaeiouNnWwYy", "ÀÈÌÒÙàèìòùǸǹẀẁỲỳ"},
	0x0301: {"AEIOUYaeiouyCcLlNnRrSsZzGgWw", "ÁÉÍÓÚÝáéíóúýĆćĹĺŃńŔŕŚśŹźǴǵẂẃ"},
	0x0302: {"AEIOUaeiouCcGgHhJjSsWwYy", "ÂÊÎÔÛâêîôûĈĉĜĝĤĥĴĵŜŝŴŵŶŷ"},
	0x0303: {"ANOanoIiUu", "ÃÑÕãñõĨĩŨũ"},
	0x0304: {"AaEeIiOoUu", "ĀāĒēĪīŌōŪū"},
	0x0306: {"AaEeGgIiOoUu", "ĂăĔĕĞğĬĭŎŏŬŭ"},
	0x0307: {"CcEeGgIZz", "ĊċĖėĠġİŻż"},
	0x0308: {"AEIOUaeiouyY", "ÄËÏÖÜäëïöüÿŸ"},
	0x030A: {"AaUu", "ÅåŮů"},
	0x030B: {"OoUu", "ŐőŰű"},
	0x030C: {"CcDdEeNnRrSsTtZz", "ČčĎďĚěŇňŘřŠšŤťŽž"},
	0x0327: {"CcSsTtGgKkLlNnRr", "ÇçŞşŢţĢģĶķĻļŅņŖŗ"},
	0x0328: {"AaEeIiUu", "ĄąĘęĮįŲų"},
}

var composeTable = func() map[[2]rune]rune {
	m := map[[2]rune]rune{}
	for mark, p := range composeMarks {
		base, out := []rune(p[0]), []rune(p[1])
		for i := range base {
			m[[2]rune{base[i], mark}] = out[i]
		}
	}
	return m
}()

// ignorableRune: removed from a skeleton (invisible, or a format,
// unassigned or private-use character).
func ignorableRune(r rune) bool {
	switch {
	case unicode.Is(unicode.Me, r), unicode.Is(unicode.Cf, r), unicode.Is(unicode.Cc, r),
		unicode.Is(unicode.Co, r):
		return true
	case !unicode.IsGraphic(r) && !unicode.IsSpace(r): // unassigned
		return true
	case r == 0x034F, r == 0x115F, r == 0x1160, r == 0x17B4, r == 0x17B5, r == 0x3164, r == 0xFFA0,
		r >= 0x180B && r <= 0x180F, r >= 0xFE00 && r <= 0xFE0F, r >= 0xE0000 && r <= 0xE0FFF,
		r == 0x2800, r == 0xFFFC, r == 0x1D159, r >= 0x1D173 && r <= 0x1D17A:
		return true
	}
	return false
}

// foldCompat maps a compatibility form to its plain letter or digit.
func foldCompat(r rune) rune {
	switch {
	case r >= 0xFF01 && r <= 0xFF5E: // full-width ASCII
		return r - 0xFEE0
	case r == 0x3000:
		return ' '
	case r >= 0x1D400 && r <= 0x1D6A3: // mathematical letters, 52 per style
		if i := (r - 0x1D400) % 52; i < 26 {
			return 'A' + i
		} else {
			return 'a' + i - 26
		}
	case r >= 0x1D7CE && r <= 0x1D7FF: // mathematical digits
		return '0' + (r-0x1D7CE)%10
	case r >= 0x24B6 && r <= 0x24CF: // circled capitals
		return 'A' + r - 0x24B6
	case r >= 0x24D0 && r <= 0x24E9:
		return 'a' + r - 0x24D0
	case r >= 0x2460 && r <= 0x2468: // circled digits 1-9
		return '1' + r - 0x2460
	case r == 0x24EA || r == 0x24FF:
		return '0'
	case r >= 0x2776 && r <= 0x277E, r >= 0x2780 && r <= 0x2788, r >= 0x278A && r <= 0x2792:
		return '1' + (r-0x2776)%10
	case r >= 0xAB70 && r <= 0xABBF: // Cherokee small letters
		return 0x13A0 + r - 0xAB70
	}
	return r
}

// callsignSkeleton: the form two look-alike names share (see above). Case
// is folded after the look-alike mapping.
func callsignSkeleton(name string) string {
	var out []rune
	space := false
	for _, r := range name {
		r = foldCompat(r)
		if unicode.Is(unicode.Mn, r) {
			// An accent on the letter before it composes with it; any
			// other combining mark is dropped.
			if n := len(out); n > 0 && !ignorableRune(r) {
				if c, ok := composeTable[[2]rune{out[n-1], r}]; ok {
					out[n-1] = unicode.ToLower(c)
					continue
				}
				// The letter before may already be folded to lower case.
				if c, ok := composeTable[[2]rune{unicode.ToUpper(out[n-1]), r}]; ok {
					out[n-1] = unicode.ToLower(c)
					continue
				}
			}
			continue
		}
		if ignorableRune(r) {
			continue
		}
		if unicode.IsSpace(r) {
			space = len(out) > 0
			continue
		}
		rs := []rune{r}
		if l, ok := lookalikeMap[r]; ok {
			rs = []rune(l)
		}
		if space {
			out = append(out, ' ')
			space = false
		}
		for _, x := range rs {
			out = append(out, unicode.ToLower(x))
		}
	}
	return string(out)
}

// loginSkeletons: the skeletons a name is compared on against account
// login names: the whole name, and without a trailing " (label)" and
// trailing dots.
func loginSkeletons(name string) []string {
	sk := []string{strings.TrimRight(callsignSkeleton(name), ". ")}
	if _, ok := trailingLabel(name); ok {
		sk = append(sk, strings.TrimRight(callsignSkeleton(name[:strings.LastIndexAny(name, "([")]), ". "))
	}
	return sk
}

// lookalikeOfLocked returns a protected name of agencyID or its partners
// that name looks like (same skeleton, different text) and that is not
// account's own, or "": an account's login name or assigned phone callsign
// (phone_callsign.go; also against name without a trailing label or dots),
// or a callsign online under another account.
// accountsOnly: compare with account login names (and assigned phone
// callsigns) only. Caller holds s.mu.
func (s *Server) lookalikeOfLocked(agencyID, name, account string, accountsOnly bool) string {
	logins := loginSkeletons(name)
	agencies := s.mutualAidAgenciesLocked(agencyID)
	for k, u := range s.users {
		if u == nil || !agencies[u.AgencyID] || k == account || u.Username == name {
			continue
		}
		other := strings.TrimRight(callsignSkeleton(u.Username), ". ")
		for _, sk := range logins {
			if sk != "" && sk == other {
				return u.Username
			}
		}
	}
	if other := s.assignedLookalikeLocked(agencies, name, account, logins); other != "" {
		return other
	}
	if accountsOnly {
		return ""
	}
	skel := callsignSkeleton(name)
	if skel == "" {
		return ""
	}
	found := ""
	s.eachClientOfLocked(agencies, func(c *Client) {
		if found == "" && (account == "" || c.Account != account) && c.Username != name &&
			callsignSkeleton(c.Username) == skel {
			found = c.Username
		}
	})
	return found
}

// callsignRefusalLocked: why account may not JOIN name in agencyID under
// the rules for new and look-alike callsigns, or "". Caller holds s.mu.
func (s *Server) callsignRefusalLocked(agencyID, name, account string) string {
	k := userKey(agencyID, name)
	if _, ok := s.users[k]; ok {
		return "" // an account's name: its owner (checked before)
	}
	if s.ownAssignedCallsignLocked(agencyID, name, account) {
		return "" // the callsign the server offers this account (phone_callsign.go)
	}
	if why := s.reservedCallsignLocked(name, account); why != "" {
		return why
	}
	if c := s.clientNamedLocked(agencyID, name); c != nil && (account == "" || c.Account == account || c.Account == "") {
		return "" // online already under this account (or a console)
	}
	if _, ok := s.lastChannel[k]; ok {
		// Used before this rule: only a look-alike of an account's login.
		if other := s.lookalikeOfLocked(agencyID, name, account, true); other != "" {
			return "it looks like \"" + other + "\", already in use"
		}
		return ""
	}
	if _, ok := s.clients[k]; ok {
		return "" // online under another account: refused later, with its own message
	}
	if why := s.newCallsignProblemLocked(name); why != "" {
		return why
	}
	if other := s.lookalikeOfLocked(agencyID, name, account, false); other != "" {
		return "it looks like \"" + other + "\", already in use"
	}
	return ""
}

// reservedCallsigns: names the server itself uses as a sender (server
// notices come from "Server", a console's texts and direct talk from
// "Dispatch (<operator>)", phones write to "Dispatch") and names a phone
// could use to pose as them. Compared on the look-alike skeleton, with and
// without a trailing " (label)", and with leading and trailing punctuation
// and brackets stripped, so "SERVER", "Dispatch (desk)", "[Server]",
// "Server:" and "Ѕerver" are all refused; and a reserved first word followed
// by a notice word ("Server Notice", "Dispatch Center") is refused too.
// "Dispatch 1", "Server 12", "Admin" and "Dispatcher" are ordinary names.
// "Command" is not on the list: units are often called that.
var reservedCallsigns = map[string]bool{"server": true, "system": true, "dispatch": true, "meshrelay": true, "meshrelay server": true}

// reservedNoticeWords: a reserved first word followed by one of these is a
// name posing as a server or dispatch message.
var reservedNoticeWords = map[string]bool{"notice": true, "alert": true, "message": true, "msg": true,
	"center": true, "centre": true, "console": true}

// reservedName: is name one of reservedCallsigns or decorated to look like
// one (see above)?
func reservedName(name string) bool {
	for _, sk := range loginSkeletons(name) {
		words := strings.FieldsFunc(sk, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
		if len(words) == 0 {
			continue
		}
		if reservedCallsigns[strings.Join(words, " ")] {
			return true
		}
		if len(words) >= 2 && reservedCallsigns[words[0]] && reservedNoticeWords[words[1]] {
			return true
		}
		// "Dispatch(desk)", "Dispatch (desk": a reserved word followed by
		// a bracket, however it ends.
		t := strings.TrimLeftFunc(sk, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
		for r := range reservedCallsigns {
			if after, ok := strings.CutPrefix(t, r); ok {
				if after = strings.TrimLeft(after, " "); strings.HasPrefix(after, "(") || strings.HasPrefix(after, "[") {
					return true
				}
			}
		}
	}
	return false
}

// dirSyncActorName: is name the directory sync's own ("directory sync",
// in any letter case, spacing or look-alike form)? Its disables are told
// from an admin's by that name (directory_sync.go), so no login, not even a
// super admin's, may have it.
func dirSyncActorName(name string) bool {
	for _, sk := range loginSkeletons(name) {
		words := strings.FieldsFunc(sk, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
		if j := strings.Join(words, " "); j == dirSyncActor || j == strings.ReplaceAll(dirSyncActor, " ", "") {
			return true
		}
	}
	return false
}

// reservedLoginRefusal: why the dashboard session sess may not give a
// login the name name, or "": an agency admin may not create or rename a
// login to a reserved name (the account could then JOIN under it as its
// own login name and appear as the server to its agency and partners); a
// super admin may.
func reservedLoginRefusal(sess *WebSession, name string) string {
	if isSuperAdmin(sess) || !reservedName(name) {
		return ""
	}
	return "\"" + name + "\" is reserved for the server and dispatch: phones would show it as the server or " +
		"dispatch. Choose another login name (only a super admin can use this one)"
}

// reservedCallsignLocked: why name, a reserved name, may not be JOINed by
// account, or "". An account whose own login name it is keeps it (a real
// account called "dispatch" made before this rule, or by a super admin).
// Caller holds s.mu.
func (s *Server) reservedCallsignLocked(name, account string) string {
	if u := s.users[account]; u != nil && strings.EqualFold(u.Username, name) {
		return ""
	}
	if reservedName(name) {
		return "\"" + name + "\" is reserved for the server and dispatch"
	}
	return ""
}
