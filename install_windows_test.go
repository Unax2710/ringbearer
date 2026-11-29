package main

import (
	"reflect"
	"testing"
)

// schtasks reads the file as UTF-16 and /Query /XML may print UTF-16 or UTF-8: non-ASCII paths must survive.
// The code page case is checked by the Windows smoke test (accented install folder).
func TestTaskXMLUTF16(t *testing.T) {
	args := []string{`C:\Users\Bénédicte\ringbearer.exe`, "run", "--supervise", "-logs", `C:\Users\Bénédicte\logs`}
	x := taskXML(args[0], args[1:], `DOM\Bénédicte`)
	if got := consoleText(utf16File(x)); got != x {
		t.Fatalf("round trip changed the text:\n%s", got)
	}
	if got, _ := parseTaskXML(consoleText(utf16File(x))); !reflect.DeepEqual(got, args) {
		t.Errorf("read back %q", got)
	}
	if got := consoleText([]byte(x)); got != x {
		t.Errorf("UTF-8 output changed:\n%s", got)
	}
}
