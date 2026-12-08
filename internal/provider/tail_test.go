package provider

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func TestTailBounded(t *testing.T) {
	var tail Tail
	for _, chunk := range []string{strings.Repeat("a", TailBytes-1), "bcd", "e"} {
		_, _ = tail.Write([]byte(chunk))
	}
	got := string(tail.Bytes())
	if len(got) != TailBytes || !strings.HasSuffix(got, "abcde") {
		t.Fatal(len(got))
	}
	_, _ = tail.Write([]byte(strings.Repeat("x", TailBytes) + "end"))
	if got = string(tail.Bytes()); len(got) != TailBytes || !strings.HasSuffix(got, "xend") {
		t.Fatal(len(got))
	}
}

func TestRunTee(t *testing.T) {
	var out, errOut bytes.Buffer
	var outTail, errTail Tail
	code, err := RunTee(nil, &out, &errOut, &outTail, &errTail)("/bin/sh", []string{"-c", "echo out; echo err >&2; exit 7"}, nil)
	if err != nil || code != 7 || out.String() != "out\n" || errOut.String() != "err\n" || string(outTail.Bytes()) != "out\n" || string(errTail.Bytes()) != "err\n" {
		t.Fatal(code, err, out.String(), errOut.String())
	}
	// A shared destination keeps one ordered stream.
	var both bytes.Buffer
	var shared, unused Tail
	code, err = RunTee(nil, &both, &both, &shared, &unused)("/bin/sh", []string{"-c", "echo 1; echo 2 >&2; echo 3"}, nil)
	if err != nil || code != 0 || both.String() != "1\n2\n3\n" || string(shared.Bytes()) != both.String() {
		t.Fatal(code, err, both.String())
	}
	// A closed downstream is not a launch failure.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	defer w.Close()
	code, err = RunTee(nil, w, &errOut, &outTail, &errTail)("/bin/sh", []string{"-c", "echo gone; exit 0"}, nil)
	if err != nil || code != 0 {
		t.Fatal(code, err)
	}
}
