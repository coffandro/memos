package files

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxTitleRunes bounds a file name taken from a note's first line.
const maxTitleRunes = 60

var (
	titleLinePrefix = regexp.MustCompile(`^(?:#{1,6}\s+|>\s*|[-*+]\s+|\d+[.)]\s+)*(?:\[[ xX]\]\s+)?`)
	titleLink       = regexp.MustCompile(`!?\[([^\]]*)\]\([^)]*\)`)
	titleTag        = regexp.MustCompile(`(^|\s)#[^\s#]+`)
	titleSpaces     = regexp.MustCompile(`\s+`)
	// titleSuffix matches the number newPath adds to tell apart notes with the
	// same title.
	titleSuffix = regexp.MustCompile(` \d+$`)
)

// titleOf derives a file name, without extension, from the first non-empty line
// of content. Markdown markers and #tags are dropped, as are the characters file
// systems refuse and those that break Obsidian links. It returns "" when nothing
// usable is left.
func titleOf(content string) string {
	line := ""
	for l := range strings.SplitSeq(content, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			line = l
			break
		}
	}
	line = titleLinePrefix.ReplaceAllString(line, "")
	line = titleLink.ReplaceAllString(line, "$1")
	line = titleTag.ReplaceAllString(line, "$1")
	line = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsControl(r), strings.ContainsRune(`\/:*?"<>|#^[]`+"`", r):
			return ' '
		case r == '*' || r == '_' || r == '~':
			return -1
		}
		return r
	}, line)
	line = strings.TrimSpace(titleSpaces.ReplaceAllString(line, " "))
	if utf8.RuneCountInString(line) > maxTitleRunes {
		line = strings.TrimSpace(string([]rune(line)[:maxTitleRunes]))
	}
	// Leading dots hide a file; trailing dots and spaces are refused on Windows.
	line = strings.TrimRight(strings.TrimLeft(line, ". "), ". ")
	if isReservedName(line) {
		return ""
	}
	return line
}

// isReservedName reports names Windows refuses as file names.
func isReservedName(name string) bool {
	switch strings.ToUpper(name) {
	case "CON", "PRN", "AUX", "NUL",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return true
	}
	return false
}

// noteName is the file name, without extension, Memos gives a memo's note.
func noteName(uid, content string) string {
	if title := titleOf(content); title != "" {
		return title
	}
	return uid
}

// hasName reports whether stem is name, or name with the number newPath adds.
func hasName(stem, name string) bool {
	return stem == name || (titleSuffix.MatchString(stem) && titleSuffix.ReplaceAllString(stem, "") == name)
}
