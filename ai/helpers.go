package ai

import "strings"

// CleanResponse normalizes an LLM response for Twitch: no newlines, no
// instruction markers, and no leading command characters (! or /), so a
// reply can never trigger a chat command.
func CleanResponse(resp string) string {
	resp = strings.TrimSpace(resp)
	resp = strings.ReplaceAll(resp, "\r", "")
	resp = strings.ReplaceAll(resp, "\n", " ")
	resp = strings.ReplaceAll(resp, "<|im_start|>", "")
	resp = strings.ReplaceAll(resp, "<|im_end|>", "")
	// Remove any leading ! and / (and the spaces between them) so that we
	// dont trigger commands, however many the model put there.
	resp = strings.TrimLeft(resp, " \t!/")
	return strings.TrimSpace(resp)
}

// TruncateRunes shortens s to at most n runes, never splitting a
// multibyte character. n <= 0 returns "".
func TruncateRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
