package agents

import "testing"

// namesAgent must match an agent by the full name or by any name token
// standing as a word — and must NOT match a name embedded inside a longer
// word. Realistic corridor dialogue addresses agents by a single name.
func TestNamesAgent(t *testing.T) {
	cases := []struct {
		text, name string
		want       bool
		why        string
	}{
		{"Christian — the ÖVP will not accept that", "Christian Stocker", true, "first-name address"},
		{"Stocker should weigh the consequences", "Christian Stocker", true, "last-name address"},
		{"Christian Stocker decides tonight", "Christian Stocker", true, "full name"},
		{"the weather in Vienna is grey", "Christian Stocker", false, "no name token"},
		{"Hankering for power", "Peter Hanke", false, "name embedded in a longer word must not match"},
		{"Meinl-Reisinger responds", "Beate Meinl-Reisinger", true, "hyphenated surname token"},
		{"Beate and Beate again", "Beate Meinl-Reisinger", true, "first name repeated"},
		{"Babler's position shifted overnight", "Andreas Babler", true, "ASCII possessive is a boundary"},
		{"Andreas\u2019s office confirmed the memo", "Andreas Babler", true, "typographic possessive is a boundary"},
		{"Babler, we need a decision", "Andreas Babler", true, "comma boundary"},
		{"Babler. The grid is failing.", "Andreas Babler", true, "full-stop boundary"},
		{"Bablerism is not a name", "Andreas Babler", false, "name embedded in a longer word must not match"},
		{"Babler\u00f6 never appears", "Andreas Babler", false, "non-ASCII letter is not a boundary"},
		{"", "Christian Stocker", false, "empty text"},
		{"Christian Stocker", "", false, "empty name"},
	}
	for _, c := range cases {
		if got := namesAgent(c.text, c.name); got != c.want {
			t.Errorf("namesAgent(%q, %q) = %v, want %v (%s)", c.text, c.name, got, c.want, c.why)
		}
	}
}
