package tools

import "testing"

func TestRuneBudget_take(t *testing.T) {
	tests := []struct {
		name     string
		budget   int
		takes    [][]string
		want     []bool
		wantLeft int
	}{
		{name: "fits", budget: 10, takes: [][]string{{"abc", "de"}}, want: []bool{true}, wantLeft: 5},
		{name: "counts runes, not bytes", budget: 3, takes: [][]string{{"ñé", "ü"}}, want: []bool{true}, wantLeft: 0},
		{name: "too big spends nothing", budget: 4, takes: [][]string{{"abcde"}, {"abcd"}}, want: []bool{false, true}, wantLeft: 0},
		{name: "exact fit then full", budget: 2, takes: [][]string{{"ab"}, {"c"}}, want: []bool{true, false}, wantLeft: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newRuneBudget(tt.budget)
			for i, fields := range tt.takes {
				if got := b.take(fields...); got != tt.want[i] {
					t.Errorf("take(%q) = %v, want %v", fields, got, tt.want[i])
				}
			}
			if b.left != tt.wantLeft {
				t.Errorf("left = %d, want %d", b.left, tt.wantLeft)
			}
		})
	}
}

func TestJSONResult(t *testing.T) {
	if r := jsonResult(map[string]int{"a": 1}); !r.Success || r.Output != `{"a":1}` {
		t.Errorf("jsonResult() = %+v", r)
	}
	if r := jsonResult(func() {}); r.Success {
		t.Errorf("jsonResult(func) = %+v, want a failure", r)
	}
}
