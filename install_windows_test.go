package main

import (
	"reflect"
	"testing"
)

// schtasks reads the file as UTF-16 and /Query /XML may print UTF-16: both ways must keep non-ASCII paths.
func TestTaskXMLUTF16(t *testing.T) {
	args := []string{`C:\Users\Bénédicte\ringbearer.exe`, "run", "--supervise", "-logs", `C:\Users\Bénédicte\logs`}
	x := taskXML(args[0], args[1:], `DOM\Bénédicte`)
	if got := utf16Text(utf16File(x)); got != x {
		t.Fatalf("round trip changed the text:\n%s", got)
	}
	if got := parseTaskXML(utf16Text(utf16File(x))); !reflect.DeepEqual(got, args) {
		t.Errorf("read back %q", got)
	}
}
