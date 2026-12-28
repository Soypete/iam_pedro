package ai

import "testing"

func Test_CleanResponse(t *testing.T) {
	tests := []struct {
		name string
		resp string
		want string
	}{
		{
			name: "Test 1",
			resp: "Hello\nWorld",
			want: "Hello World",
		},
		{
			name: "Test 2",
			resp: "<|im_start|> \nTtocsNeb: hi",
			want: "TtocsNeb: hi",
		},
		{
			name: "newline before command",
			resp: "\n!ban x",
			want: "ban x",
		},
		{
			name: "slash space slash",
			resp: "/ /me hi",
			want: "me hi",
		},
		{
			name: "double bang",
			resp: "!!x",
			want: "x",
		},
		{
			name: "crlf before slash",
			resp: "\r\n/x",
			want: "x",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := CleanResponse(tt.resp); got != tt.want {
				t.Errorf("CleanResponse() = %v, want %v", got, tt.want)
			}
		})
	}
}

func Test_TruncateRunes(t *testing.T) {
	if got := TruncateRunes("hello", 10); got != "hello" {
		t.Errorf("TruncateRunes(short) = %q", got)
	}
	if got := TruncateRunes("hello world", 5); got != "hello" {
		t.Errorf("TruncateRunes = %q, want hello", got)
	}
	// Rune safety: no split multibyte characters.
	if got := TruncateRunes("héllo wörld", 6); got != "héllo " {
		t.Errorf("TruncateRunes(rune) = %q", got)
	}
	// n <= 0 returns "".
	if got := TruncateRunes("hello", 0); got != "" {
		t.Errorf("TruncateRunes(n=0) = %q, want empty", got)
	}
	if got := TruncateRunes("hello", -1); got != "" {
		t.Errorf("TruncateRunes(n<0) = %q, want empty", got)
	}
}
