package pull

import "testing"

func TestParseYtDlp(t *testing.T) {
	casos := []struct {
		nombre, salida, pinned string
		status                 LiveStatus
		url                    string
	}{
		{"en vivo", "abc123\tis_live\thttps://manifest/x.m3u8\tMañanera", "", StatusLive, "https://manifest/x.m3u8"},
		{"terminó", "abc123\twas_live\thttps://vod/x\tMañanera", "abc123", StatusEnded, ""},
		{"post_live", "abc123\tpost_live\thttps://vod/x\tMañanera", "abc123", StatusEnded, ""},
		{"programado", "abc123\tis_upcoming\tNA\tMañanera", "", StatusOffline, ""},
		{"video normal fijado", "abc123\tnot_live\thttps://vod/x\tX", "abc123", StatusEnded, ""},
		{"video normal sin fijar", "abc123\tnot_live\thttps://vod/x\tX", "", StatusOffline, ""},
		{"avisos antes", "WARNING: algo\nabc123\tis_live\thttps://m/x.m3u8\tT", "", StatusLive, "https://m/x.m3u8"},
	}
	for _, c := range casos {
		t.Run(c.nombre, func(t *testing.T) {
			r, err := parseYtDlp(c.salida, c.pinned)
			if err != nil {
				t.Fatal(err)
			}
			if r.Status != c.status || r.MediaURL != c.url || r.VideoID != "abc123" {
				t.Errorf("= %+v, quería status %s url %q", r, c.status, c.url)
			}
		})
	}
	if _, err := parseYtDlp("basura", ""); err == nil {
		t.Error("una salida sin tabuladores debería ser un error")
	}
}

func TestEsDirecta(t *testing.T) {
	for raw, quiero := range map[string]bool{
		"https://www.youtube.com/@GobiernodeMexico/live": false,
		"https://youtu.be/abc":                           false,
		"https://cdn.example.com/live/index.m3u8":        true,
		"https://cdn.example.com/live/index.M3U8?tok=1":  true,
		"rtmp://otro.server/live/clave":                  true,
		"srt://host:9000":                                true,
		"https://www.facebook.com/algo/videos/1":         false,
	} {
		if got := esDirecta(raw); got != quiero {
			t.Errorf("esDirecta(%q) = %v, quería %v", raw, got, quiero)
		}
	}
}

func TestValidateURL(t *testing.T) {
	for _, ok := range []string{"https://www.youtube.com/@x/live", "rtmp://h/app/k", " https://h/x.m3u8 "} {
		if err := ValidateURL(ok); err != nil {
			t.Errorf("ValidateURL(%q) = %v", ok, err)
		}
	}
	for _, mal := range []string{"", "youtube.com/x", "file:///etc/passwd", "javascript:alert(1)", "ftp://h/x"} {
		if err := ValidateURL(mal); err == nil {
			t.Errorf("ValidateURL(%q) debería fallar", mal)
		}
	}
}
