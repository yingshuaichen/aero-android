package webview

import (
	"encoding/json"
	"testing"
)

func FuzzParseProcNetUnixSocketsAndValidators(f *testing.F) {
	f.Add("Num RefCount Protocol Flags Type St Inode Path\n00000000: 00000002 00000000 00010000 0001 01 12345 @webview_devtools_remote_4210\n00000001: 00000002 00000000 00010000 0001 01 12346 @chrome_devtools_remote\n")
	f.Add("webview_devtools_remote_9999")
	f.Add("../../../etc/passwd")
	f.Add(`{"a":1,"b":"hello"}`)
	f.Add("")

	f.Fuzz(func(t *testing.T, raw string) {
		if len(raw) > 64*1024 {
			return
		}
		socks := ParseProcNetUnixSockets(raw)
		for _, s := range socks {
			if err := ValidateSocketName(s); err != nil {
				t.Fatalf("ParseProcNetUnixSockets returned invalid socket %q: %v", s, err)
			}
		}
		_ = ValidateSocketName(raw)
		_ = ValidateTargetID(raw)
		_ = formatCDPRemoteObject("object", "", raw, json.RawMessage(raw))
	})
}
