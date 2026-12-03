package domain

import (
	"path"
	"regexp"
	"strconv"
	"strings"
)

var explicitDisc = regexp.MustCompile(`(?i)(?:^|[-_. ])(?:cd|disc|part)[-_ ]?0*([1-9][0-9]?)(?:[^a-z0-9]|$)`)

// ExplicitDiscNumber recognizes disc markers without interpreting catalogue numbers as discs.
func ExplicitDiscNumber(name, code string) int {
	if code != "" {
		name = strings.ReplaceAll(strings.ToUpper(name), strings.ToUpper(code), " ")
	}
	match := explicitDisc.FindStringSubmatch(name)
	if match == nil {
		return 0
	}
	number, _ := strconv.Atoi(match[1])
	return number
}

// MinVideoSize is the minimum file size to qualify for video identification (100MB).
const MinVideoSize int64 = 100 << 20

// IsVideo reports whether a filename has a recognized video extension.
func IsVideo(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".mp4", ".mkv", ".avi", ".mov", ".wmv", ".flv", ".webm", ".m4v", ".ts", ".m2ts", ".mts", ".mpg", ".mpeg", ".vob":
		return true
	default:
		return false
	}
}

// IsSTRM reports whether a filename has a recognized STRM extension.
func IsSTRM(name string) bool {
	return strings.EqualFold(path.Ext(name), ".strm")
}

// IsMedia reports whether a filename has a recognized video or STRM extension.
func IsMedia(name string) bool {
	return IsVideo(name) || IsSTRM(name)
}

// IsSubtitle reports whether a filename has a recognized subtitle extension.
func IsSubtitle(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".srt", ".vtt", ".ass", ".ssa":
		return true
	default:
		return false
	}
}
