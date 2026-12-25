package worker

import (
	"encoding/json"
	"testing"
)

// The hand-written frame is the JSON Call would send, for any bytes (SR1 L16).
func TestSecretFrameIsJSON(t *testing.T) {
	values := [][]byte{[]byte("pass-MARKER"), []byte(`q"uo\te` + "\n\t\x01"), []byte("Żółw 日本 🔑"), {0xff, 'a', 0xc3}}
	for _, v := range values {
		frame := secretFrame(7, OpEngineProtect, []Field{{Name: "origin", Value: []byte("https://bank.example")},
			{Name: "password", Value: v}})
		var got struct {
			ID   uint32            `json:"id"`
			Op   string            `json:"op"`
			Args map[string]string `json:"args"`
		}
		if err := json.Unmarshal(frame, &got); err != nil {
			t.Fatalf("%q: %v in %s", v, err, frame)
		}
		want := string(v)
		if v[0] == 0xff {
			want = "�a�"
		}
		if got.ID != 7 || got.Op != OpEngineProtect || got.Args["origin"] != "https://bank.example" ||
			got.Args["password"] != want {
			t.Fatalf("%q: %+v", v, got)
		}
	}
}
