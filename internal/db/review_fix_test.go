package db

import (
	"testing"
)

func TestReviewFix_TouchesSQLTableVariants(t *testing.T) {
	cases := []struct {
		sql   string
		table string
		want  bool
	}{
		{`UPDATE OR IGNORE site SET pri = 1 WHERE id = 1`, "site", true},
		{"UPDATE OR REPLACE\n\t`site`\nSET pri = 2", "site", true},
		{`INSERT INTO main."site" (name) VALUES ('x')`, "site", true},
		{`DELETE FROM public.[site] WHERE id = 1`, "site", true},
		{`DELETE FROM ONLY "user" WHERE id = 1`, "user", true},
		{`UPDATE systemconfig SET value = '1'`, "systemconfig", true},
		{`INSERT INTO siteuserdata (domain) VALUES ('a')`, "site", false},
		{`UPDATE subscribe SET sites = '[1]'`, "site", false},
		{`UPDATE downloadhistory SET site = 'pt'`, "site", false},
		{`UPDATE userconfig SET value = 'x'`, "user", false},
	}
	for _, tc := range cases {
		got := touchesSQLTable(tc.sql, tc.table)
		// touchesSQLTable expects lowercase SQL
		if got != tc.want {
			gotLow := touchesSQLTable(stringsToLowerASCII(tc.sql), tc.table)
			if gotLow != tc.want {
				t.Fatalf("touchesSQLTable(%q, %q) = %v, want %v", tc.sql, tc.table, gotLow, tc.want)
			}
		}
	}
}

func stringsToLowerASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}
