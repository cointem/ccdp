package computer

import (
	"fmt"
	"strings"
)

// macOS virtual key codes. Chords press and release within one native call;
// there is deliberately no persistent key-down or button-down operation.
var keyCodes = map[string]uint16{
	"a": 0, "s": 1, "d": 2, "f": 3, "h": 4, "g": 5, "z": 6, "x": 7, "c": 8, "v": 9, "b": 11,
	"q": 12, "w": 13, "e": 14, "r": 15, "y": 16, "t": 17, "1": 18, "2": 19, "3": 20, "4": 21,
	"6": 22, "5": 23, "=": 24, "9": 25, "7": 26, "-": 27, "8": 28, "0": 29, "]": 30,
	"o": 31, "u": 32, "[": 33, "i": 34, "p": 35, "enter": 36, "l": 37, "j": 38, "'": 39,
	"k": 40, ";": 41, "\\": 42, ",": 43, "/": 44, "n": 45, "m": 46, ".": 47,
	"tab": 48, "space": 49, "`": 50, "backspace": 51, "escape": 53,
	"f1": 122, "f2": 120, "f3": 99, "f4": 118, "f5": 96, "f6": 97, "f7": 98, "f8": 100,
	"f9": 101, "f10": 109, "f11": 103, "f12": 111,
	"home": 115, "end": 119, "pageup": 116, "pagedown": 121, "delete": 117,
	"left": 123, "right": 124, "down": 125, "up": 126,
}

var keyAliases = map[string]string{
	"return":      "enter",
	"esc":         "escape",
	"bs":          "backspace",
	"bksp":        "backspace",
	"del":         "delete",
	"pgup":        "pageup",
	"page_up":     "pageup",
	"pgdn":        "pagedown",
	"page_down":   "pagedown",
	"arrowup":     "up",
	"arrow_up":    "up",
	"arrowdown":   "down",
	"arrow_down":  "down",
	"arrowleft":   "left",
	"arrow_left":  "left",
	"arrowright":  "right",
	"arrow_right": "right",
	"spc":         "space",
}

func modifierFlag(name string) (uint64, bool) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "cmd", "command", "meta", "super":
		return 1 << 20, true
	case "shift":
		return 1 << 17, true
	case "alt", "opt", "option":
		return 1 << 19, true
	case "ctrl", "control":
		return 1 << 18, true
	default:
		return 0, false
	}
}

func parseModifiers(mods []string) (uint64, error) {
	var flags uint64
	for _, m := range mods {
		flag, ok := modifierFlag(m)
		if !ok {
			return 0, fmt.Errorf("unknown key modifier %q", m)
		}
		flags |= flag
	}
	return flags, nil
}

func parseKey(key string) (uint16, uint64, error) {
	trimmed := strings.TrimSpace(key)
	if trimmed == "" {
		return 0, 0, fmt.Errorf("unsupported key %q", key)
	}
	parts := strings.Split(strings.ToLower(trimmed), "+")
	var flags uint64
	for _, part := range parts[:len(parts)-1] {
		flag, ok := modifierFlag(part)
		if !ok {
			return 0, 0, fmt.Errorf("unknown key modifier %q", strings.TrimSpace(part))
		}
		flags |= flag
	}
	mainKey := strings.TrimSpace(parts[len(parts)-1])
	if alias, ok := keyAliases[mainKey]; ok {
		mainKey = alias
	}
	code, ok := keyCodes[mainKey]
	if !ok {
		return 0, 0, fmt.Errorf("unsupported key %q", key)
	}
	return code, flags, nil
}
