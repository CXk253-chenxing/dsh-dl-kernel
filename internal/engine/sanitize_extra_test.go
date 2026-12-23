package engine

import "testing"

func TestSanitizeNameWindowsReserved(t *testing.T) {
	for _, bad := range []string{"CON", "con.txt", "PRN", "AUX", "NUL", "COM1", "com9.log", "LPT1", "file.", "file ", "a:b", "a<b"} {
		if got := sanitizeName(bad); got != "" && got == bad {
			t.Errorf("sanitizeName(%q) = %q, expected sanitized or empty", bad, got)
		}
	}
	if got := sanitizeName("CON"); got != "" {
		t.Errorf("CON should become empty, got %q", got)
	}
	if got := sanitizeName("COM1.txt"); got != "" {
		t.Errorf("COM1.txt should become empty, got %q", got)
	}
	if got := sanitizeName("normal.txt"); got != "normal.txt" {
		t.Errorf("normal.txt changed: %q", got)
	}
}
