package core

import (
	"strings"
	"testing"
)

func TestDetectsChromeOriginArg(t *testing.T) {
	if !IsNativeHostInvocation([]string{"chrome-extension://agkijomhcpkgagodkkjknfnocfnalmcc/"}) {
		t.Fatal("expected chrome-extension:// to be detected")
	}
	if !IsNativeHostInvocation([]string{"--native-host"}) {
		t.Fatal("expected --native-host to be detected")
	}
	if IsNativeHostInvocation([]string{"https://example.com/a.zip"}) {
		t.Fatal("plain URL must not be treated as native host invocation")
	}
}

func TestEmptyURLRejected(t *testing.T) {
	reply := HandleNativeMessage([]byte(`{"url":""}`))
	if ok, _ := reply["ok"].(bool); ok {
		t.Fatalf("expected ok=false, got %+v", reply)
	}
	errMsg, _ := reply["error"].(string)
	if !strings.Contains(errMsg, "empty") {
		t.Fatalf("expected empty url error, got %q", errMsg)
	}
}
