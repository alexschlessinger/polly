package rex

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

type keyEvent struct {
	Key                string `json:"key"`
	Mods               string `json:"mods"`
	ConsumedMods       string `json:"consumed_mods"`
	Text               string `json:"text"`
	UnshiftedCodepoint int    `json:"unshifted_codepoint"`
	Composing          bool   `json:"composing"`
	Action             string `json:"action"`
}

// parseKeyEvent converts Rex key-name syntax (for example "enter", "ctrl+c",
// "shift+g", "alt+left", "[Slash]") into the key event payload accepted by
// block.event (type "key") and client.key.
func parseKeyEvent(spec string) (keyEvent, error) {
	if spec == "" {
		return keyEvent{}, fmt.Errorf("empty key specification")
	}

	var shift, ctrl, alt, super bool
	rem := spec
	for {
		idx := strings.IndexByte(rem, '+')
		if idx <= 0 || idx == len(rem)-1 {
			break
		}
		prefix := strings.ToLower(rem[:idx])
		switch prefix {
		case "shift":
			shift = true
		case "ctrl", "control":
			ctrl = true
		case "alt", "opt", "option":
			alt = true
		case "super", "cmd", "command", "meta":
			super = true
		default:
			goto doneMods
		}
		rem = rem[idx+1:]
	}
doneMods:

	ev := keyEvent{Action: "press"}
	var consumedShift bool

	// Physical key bracket syntax, e.g. [KeyK], [Slash], [ArrowUp].
	if strings.HasPrefix(rem, "[") && strings.HasSuffix(rem, "]") && len(rem) > 2 {
		code := pascalToSnakeKey(rem[1 : len(rem)-1])
		if !validW3CKeys[code] {
			return keyEvent{}, fmt.Errorf("unknown physical key %q", rem)
		}
		ev.Key = code
		ev.Mods = formatMods(shift, ctrl, alt, super)
		return ev, nil
	}

	lower := strings.ToLower(rem)
	if named, ok := namedKeys[lower]; ok {
		ev.Key = named.key
		ev.UnshiftedCodepoint = int(named.codepoint)
		if named.text != "" && !ctrl && !alt && !super {
			ev.Text = named.text
		}
		ev.Mods = formatMods(shift, ctrl, alt, super)
		return ev, nil
	}

	// Function keys f1..f25.
	if len(lower) >= 2 && lower[0] == 'f' {
		if n, err := strconv.Atoi(lower[1:]); err == nil && n >= 1 && n <= 25 {
			ev.Key = lower
			ev.Mods = formatMods(shift, ctrl, alt, super)
			return ev, nil
		}
	}

	// Single Unicode character.
	r, size := utf8.DecodeRuneInString(rem)
	if size != len(rem) || r == utf8.RuneError {
		return keyEvent{}, fmt.Errorf("unknown key %q", spec)
	}

	switch {
	case r >= 'a' && r <= 'z':
		ev.Key = "key_" + string(r)
		ev.UnshiftedCodepoint = int(r)
		if !ctrl && !alt && !super {
			if shift {
				ev.Text = string(unicode.ToUpper(r))
				consumedShift = true
			} else {
				ev.Text = string(r)
			}
		}
	case r >= 'A' && r <= 'Z':
		low := unicode.ToLower(r)
		shift = true
		ev.Key = "key_" + string(low)
		ev.UnshiftedCodepoint = int(low)
		if !ctrl && !alt && !super {
			ev.Text = string(r)
			consumedShift = true
		}
	case r >= '0' && r <= '9':
		ev.Key = "digit_" + string(r)
		ev.UnshiftedCodepoint = int(r)
		if !ctrl && !alt && !super {
			if shift {
				if sym, ok := shiftedDigit[r]; ok {
					ev.Text = string(sym)
					consumedShift = true
				}
			} else {
				ev.Text = string(r)
			}
		}
	default:
		if p, ok := punctKeys[r]; ok {
			ev.Key = p.key
			ev.UnshiftedCodepoint = int(p.unshifted)
			if p.shifted {
				shift = true
			}
			if !ctrl && !alt && !super {
				if p.shifted {
					ev.Text = string(r)
					consumedShift = true
				} else if shift && p.shiftedRune != 0 {
					ev.Text = string(p.shiftedRune)
					consumedShift = true
				} else {
					ev.Text = string(r)
				}
			}
		} else {
			ev.Key = "unidentified"
			ev.UnshiftedCodepoint = int(unicode.ToLower(r))
			if !ctrl && !alt && !super {
				ev.Text = string(r)
			}
		}
	}

	ev.Mods = formatMods(shift, ctrl, alt, super)
	if consumedShift {
		ev.ConsumedMods = "shift"
	}
	return ev, nil
}

func formatMods(shift, ctrl, alt, super bool) string {
	var parts []string
	if shift {
		parts = append(parts, "shift")
	}
	if ctrl {
		parts = append(parts, "ctrl")
	}
	if alt {
		parts = append(parts, "alt")
	}
	if super {
		parts = append(parts, "super")
	}
	return strings.Join(parts, "+")
}

func pascalToSnakeKey(s string) string {
	if s == "" {
		return ""
	}
	if strings.Contains(s, "_") {
		return strings.ToLower(s)
	}
	var b strings.Builder
	runes := []rune(s)
	for i, r := range runes {
		if i > 0 {
			prev := runes[i-1]
			isUpper := unicode.IsUpper(r)
			isDigit := unicode.IsDigit(r)
			prevDigit := unicode.IsDigit(prev)
			prevLower := unicode.IsLower(prev)
			// Keep f1..f25 as "f12" rather than "f_12".
			isFuncNum := i == 1 && (prev == 'F' || prev == 'f') && isDigit
			if !isFuncNum && ((isUpper && !unicode.IsUpper(prev)) || (isDigit && !prevDigit) || (prevLower && isUpper)) {
				b.WriteByte('_')
			}
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

type namedKeySpec struct {
	key       string
	codepoint rune
	text      string
}

var namedKeys = map[string]namedKeySpec{
	"enter":     {key: "enter"},
	"return":    {key: "enter"},
	"cr":        {key: "enter"},
	"tab":       {key: "tab"},
	"esc":       {key: "escape"},
	"escape":    {key: "escape"},
	"bs":        {key: "backspace"},
	"backspace": {key: "backspace"},
	"space":     {key: "space", codepoint: ' ', text: " "},
	"spc":       {key: "space", codepoint: ' ', text: " "},
	"up":        {key: "arrow_up"},
	"arrow_up":  {key: "arrow_up"},
	"down":      {key: "arrow_down"},
	"arrow_down": {
		key: "arrow_down",
	},
	"left":        {key: "arrow_left"},
	"arrow_left":  {key: "arrow_left"},
	"right":       {key: "arrow_right"},
	"arrow_right": {key: "arrow_right"},
	"home":        {key: "home"},
	"end":         {key: "end"},
	"pgup":        {key: "page_up"},
	"pageup":      {key: "page_up"},
	"page_up":     {key: "page_up"},
	"pgdn":        {key: "page_down"},
	"pgdown":      {key: "page_down"},
	"pagedown":    {key: "page_down"},
	"page_down":   {key: "page_down"},
	"ins":         {key: "insert"},
	"insert":      {key: "insert"},
	"del":         {key: "delete"},
	"delete":      {key: "delete"},
}

var shiftedDigit = map[rune]rune{
	'1': '!', '2': '@', '3': '#', '4': '$', '5': '%',
	'6': '^', '7': '&', '8': '*', '9': '(', '0': ')',
}

type punctKeySpec struct {
	key         string
	unshifted   rune
	shifted     bool
	shiftedRune rune
}

var punctKeys = map[rune]punctKeySpec{
	' ':  {key: "space", unshifted: ' '},
	'`':  {key: "backquote", unshifted: '`', shiftedRune: '~'},
	'~':  {key: "backquote", unshifted: '`', shifted: true},
	'-':  {key: "minus", unshifted: '-', shiftedRune: '_'},
	'_':  {key: "minus", unshifted: '-', shifted: true},
	'=':  {key: "equal", unshifted: '=', shiftedRune: '+'},
	'+':  {key: "equal", unshifted: '=', shifted: true},
	'[':  {key: "bracket_left", unshifted: '[', shiftedRune: '{'},
	'{':  {key: "bracket_left", unshifted: '[', shifted: true},
	']':  {key: "bracket_right", unshifted: ']', shiftedRune: '}'},
	'}':  {key: "bracket_right", unshifted: ']', shifted: true},
	'\\': {key: "backslash", unshifted: '\\', shiftedRune: '|'},
	'|':  {key: "backslash", unshifted: '\\', shifted: true},
	';':  {key: "semicolon", unshifted: ';', shiftedRune: ':'},
	':':  {key: "semicolon", unshifted: ';', shifted: true},
	'\'': {key: "quote", unshifted: '\'', shiftedRune: '"'},
	'"':  {key: "quote", unshifted: '\'', shifted: true},
	',':  {key: "comma", unshifted: ',', shiftedRune: '<'},
	'<':  {key: "comma", unshifted: ',', shifted: true},
	'.':  {key: "period", unshifted: '.', shiftedRune: '>'},
	'>':  {key: "period", unshifted: '.', shifted: true},
	'/':  {key: "slash", unshifted: '/', shiftedRune: '?'},
	'?':  {key: "slash", unshifted: '/', shifted: true},
	'!':  {key: "digit_1", unshifted: '1', shifted: true},
	'@':  {key: "digit_2", unshifted: '2', shifted: true},
	'#':  {key: "digit_3", unshifted: '3', shifted: true},
	'$':  {key: "digit_4", unshifted: '4', shifted: true},
	'%':  {key: "digit_5", unshifted: '5', shifted: true},
	'^':  {key: "digit_6", unshifted: '6', shifted: true},
	'&':  {key: "digit_7", unshifted: '7', shifted: true},
	'*':  {key: "digit_8", unshifted: '8', shifted: true},
	'(':  {key: "digit_9", unshifted: '9', shifted: true},
	')':  {key: "digit_0", unshifted: '0', shifted: true},
}

var validW3CKeys = map[string]bool{
	"unidentified": true, "backquote": true, "backslash": true,
	"bracket_left": true, "bracket_right": true, "comma": true,
	"digit_0": true, "digit_1": true, "digit_2": true, "digit_3": true, "digit_4": true,
	"digit_5": true, "digit_6": true, "digit_7": true, "digit_8": true, "digit_9": true,
	"equal": true, "intl_backslash": true, "intl_ro": true, "intl_yen": true,
	"key_a": true, "key_b": true, "key_c": true, "key_d": true, "key_e": true,
	"key_f": true, "key_g": true, "key_h": true, "key_i": true, "key_j": true,
	"key_k": true, "key_l": true, "key_m": true, "key_n": true, "key_o": true,
	"key_p": true, "key_q": true, "key_r": true, "key_s": true, "key_t": true,
	"key_u": true, "key_v": true, "key_w": true, "key_x": true, "key_y": true, "key_z": true,
	"minus": true, "period": true, "quote": true, "semicolon": true, "slash": true,
	"alt_left": true, "alt_right": true, "backspace": true, "caps_lock": true,
	"context_menu": true, "control_left": true, "control_right": true,
	"enter": true, "meta_left": true, "meta_right": true, "shift_left": true, "shift_right": true,
	"space": true, "tab": true, "convert": true, "kana_mode": true, "non_convert": true,
	"delete": true, "end": true, "help": true, "home": true, "insert": true,
	"page_down": true, "page_up": true,
	"arrow_down": true, "arrow_left": true, "arrow_right": true, "arrow_up": true,
	"num_lock": true, "numpad_0": true, "numpad_1": true, "numpad_2": true, "numpad_3": true,
	"numpad_4": true, "numpad_5": true, "numpad_6": true, "numpad_7": true, "numpad_8": true, "numpad_9": true,
	"numpad_add": true, "numpad_backspace": true, "numpad_clear": true, "numpad_clear_entry": true,
	"numpad_comma": true, "numpad_decimal": true, "numpad_divide": true, "numpad_enter": true,
	"numpad_equal": true, "numpad_memory_add": true, "numpad_memory_clear": true,
	"numpad_memory_recall": true, "numpad_memory_store": true, "numpad_memory_subtract": true,
	"numpad_multiply": true, "numpad_paren_left": true, "numpad_paren_right": true,
	"numpad_subtract": true, "numpad_separator": true,
	"numpad_up": true, "numpad_down": true, "numpad_right": true, "numpad_left": true,
	"numpad_begin": true, "numpad_home": true, "numpad_end": true, "numpad_insert": true,
	"numpad_delete": true, "numpad_page_up": true, "numpad_page_down": true,
	"escape": true,
	"f1":     true, "f2": true, "f3": true, "f4": true, "f5": true,
	"f6": true, "f7": true, "f8": true, "f9": true, "f10": true,
	"f11": true, "f12": true, "f13": true, "f14": true, "f15": true,
	"f16": true, "f17": true, "f18": true, "f19": true, "f20": true,
	"f21": true, "f22": true, "f23": true, "f24": true, "f25": true,
	"fn": true, "fn_lock": true, "print_screen": true, "scroll_lock": true, "pause": true,
	"browser_back": true, "browser_favorites": true, "browser_forward": true,
	"browser_home": true, "browser_refresh": true, "browser_search": true, "browser_stop": true,
	"eject": true, "launch_app_1": true, "launch_app_2": true, "launch_mail": true,
	"media_play_pause": true, "media_select": true, "media_stop": true,
	"media_track_next": true, "media_track_previous": true, "power": true, "sleep": true,
	"audio_volume_down": true, "audio_volume_mute": true, "audio_volume_up": true,
	"wake_up": true, "copy": true, "cut": true, "paste": true,
}
