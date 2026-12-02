package pull

import "testing"

func TestParseYtDlp(t *testing.T) {
	casos := []struct {
		nombre, salida, pinned string
		status                 LiveStatus
		video, audio           string
	}{
		{"combinado", "abc123\tis_live\tMañanera\nhttps://m/x.m3u8\n", "", StatusLive, "https://m/x.m3u8", ""},
		{"video y audio separados", "abc123\tis_live\tMañanera\nhttps://m/v.m3u8\nhttps://m/a.m3u8\n", "",
			StatusLive, "https://m/v.m3u8", "https://m/a.m3u8"},
		{"terminó", "abc123\twas_live\tMañanera\nhttps://vod/x\n", "abc123", StatusEnded, "", ""},
		{"post_live", "abc123\tpost_live\tMañanera\nhttps://vod/x\n", "abc123", StatusEnded, "", ""},
		{"programado", "abc123\tis_upcoming\tMañanera\nNA\n", "", StatusOffline, "", ""},
		{"video normal fijado", "abc123\tnot_live\tX\nhttps://vod/x\n", "abc123", StatusEnded, "", ""},
		{"video normal sin fijar", "abc123\tnot_live\tX\nhttps://vod/x\n", "", StatusOffline, "", ""},
		{"avisos antes", "WARNING: algo\nabc123\tis_live\tT\nhttps://m/x.m3u8\n", "", StatusLive, "https://m/x.m3u8", ""},
		{"título con tabulador", "abc123\tis_live\tUno\tDos\nhttps://m/x.m3u8\n", "", StatusLive, "https://m/x.m3u8", ""},
	}
	for _, c := range casos {
		t.Run(c.nombre, func(t *testing.T) {
			r, err := parseYtDlp(c.salida, c.pinned)
			if err != nil {
				t.Fatal(err)
			}
			if r.Status != c.status || r.MediaURL != c.video || r.AudioURL != c.audio || r.VideoID != "abc123" {
				t.Errorf("= %+v, quería status %s video %q audio %q", r, c.status, c.video, c.audio)
			}
		})
	}
	if _, err := parseYtDlp("basura", ""); err == nil {
		t.Error("una salida sin tabuladores debería ser un error")
	}
	if _, err := parseYtDlp("abc\tis_live\tT\n", ""); err == nil {
		t.Error("un directo sin URLs debería ser un error")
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
