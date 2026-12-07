package logx

import (
	"bytes"
	"log"
	"strings"
	"testing"
)

func TestDebugfOnlyAtDebugLevel(t *testing.T) {
	var out bytes.Buffer
	before := log.Writer()
	log.SetOutput(&out)
	t.Cleanup(func() {
		log.SetOutput(before)
		_ = SetLevel("info")
	})
	Debugf("quiet %d", 1)
	if out.Len() != 0 || Debug() {
		t.Fatalf("logged at the default level: %q", out.String())
	}
	if err := SetLevel("debug"); err != nil {
		t.Fatal(err)
	}
	Debugf("loud %d", 2)
	if !strings.Contains(out.String(), "loud 2") || !Debug() {
		t.Fatalf("not logged at debug: %q", out.String())
	}
	if err := SetLevel("loud"); err == nil {
		t.Fatal("unknown level accepted")
	}
}
