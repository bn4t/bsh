package history

import (
	"slices"
	"testing"
)

// What bash 5.3 splits these into, according to !:0, !:1 and so on.
func TestWords(t *testing.T) {
	for _, tc := range []struct {
		line string
		want []string
	}{
		{"echo a  b", []string{"echo", "a", "b"}},
		{`echo "a b" 'c d' e\ f`, []string{"echo", `"a b"`, `'c d'`, `e\ f`}},
		{"a;b&&c||d|e&", []string{"a", ";", "b", "&&", "c", "||", "d", "|", "e", "&"}},
		{"cmd 2>&1 >x >>y <z", []string{"cmd", "2>&1", ">", "x", ">>", "y", "<", "z"}},
		{"cmd &>all 3<&- >|f <<<w", []string{"cmd", "&>", "all", "3<&-", ">|", "f", "<<<", "w"}},
		{"echo $(a b) `c d` $((1 + 2))", []string{"echo", "$(a b)", "`c d`", "$((1 + 2))"}},
		{"diff <(a b) >(c)", []string{"diff", "<(a b)", ">(c)"}},
		{"(a b)", []string{"(", "a", "b", ")"}},
		{"a b # c d", []string{"a", "b"}},
		{"a#b", []string{"a#b"}},
		{`"open`, []string{`"open`}},
		{`end\`, []string{`end\`}},
		{"", nil},
	} {
		if got := Words(tc.line); !slices.Equal(got, tc.want) {
			t.Errorf("Words(%q) = %q, want %q", tc.line, got, tc.want)
		}
	}
}
