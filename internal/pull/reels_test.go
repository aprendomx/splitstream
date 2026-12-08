package pull

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aprendomx/splitstream/internal/relay"
)

func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestListReels(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"b.MP4", "a.mov", "c.txt", ".oculto.mp4"} {
		touch(t, filepath.Join(dir, n))
	}
	if err := os.Mkdir(filepath.Join(dir, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	touch(t, filepath.Join(dir, "d", "e.mp4"))
	got, err := ListReels(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{filepath.Join(dir, "a.mov"), filepath.Join(dir, "b.MP4")}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ListReels = %v, quería %v", got, want)
	}
}

// reelHarness arma un reelPlayer con un fakeRunner. Cada reel con modo "eof" termina
// solo tras unos frames.
type reelHarness struct {
	dir     string
	run     *fakeRunner
	player  *reelPlayer
	mu      sync.Mutex
	played  []string
	frames  map[string]int // frames de video emitidos, por reel
	current string
	events  []string // "kind:mensaje"
	segs    int
	hasAud  func(string) bool
}

func newReelHarness(t *testing.T, names ...string) *reelHarness {
	t.Helper()
	h := &reelHarness{dir: t.TempDir(), run: newFakeRunner(), frames: map[string]int{}}
	h.hasAud = func(string) bool { return true }
	for _, n := range names {
		h.add(t, n, "eof")
	}
	h.player = &reelPlayer{
		runner:   h.run,
		dir:      h.dir,
		encode:   Encode{Fixed: true},
		hasAudio: func(p string) bool { return h.hasAud(p) },
		events: func(level, kind, msg string) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.events = append(h.events, kind+":"+msg)
		},
		onReel: func(name string) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.played = append(h.played, name)
			h.current = name
		},
		segment: func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.segs++
		},
	}
	return h
}

func (h *reelHarness) add(t *testing.T, name, mode string) {
	t.Helper()
	touch(t, filepath.Join(h.dir, name))
	h.run.setMode(filepath.Join(h.dir, name), mode)
}

func (h *reelHarness) playedList() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.played...)
}

func (h *reelHarness) hasEvent(kind string) (string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, e := range h.events {
		if strings.HasPrefix(e, kind+":") {
			return e, true
		}
	}
	return "", false
}

func (h *reelHarness) start(ctx context.Context, emit func(m *relay.Message) bool) chan error {
	h.player.emit = func(_ context.Context, m *relay.Message) bool {
		h.mu.Lock()
		if m.Kind == relay.KindVideo && !m.IsSeqHeader {
			h.frames[h.current]++
		}
		h.mu.Unlock()
		return emit(m)
	}
	done := make(chan error, 1)
	go func() { done <- h.player.run(ctx) }()
	return done
}

func esperar(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	dl := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(dl) {
			t.Fatal("tiempo agotado: " + msg)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestReelsEnBucleYRelistado(t *testing.T) {
	h := newReelHarness(t, "a.mp4", "b.mp4")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	added := false
	done := h.start(ctx, func(*relay.Message) bool {
		if !added && len(h.playedList()) >= 2 {
			added = true
			h.add(t, "c.mp4", "eof")
		}
		return true
	})
	esperar(t, func() bool { return len(h.playedList()) >= 6 }, "seis reels")
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("run = %v, quería nil", err)
	}
	got := h.playedList()[:5]
	want := []string{"a.mp4", "b.mp4", "a.mp4", "b.mp4", "c.mp4"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("secuencia = %v, quería %v", got, want)
	}
	if h.segs < 5 {
		t.Errorf("segment llamado %d veces, quería al menos 5", h.segs)
	}
	if sp := h.run.lastSpec(filepath.Join(h.dir, "a.mp4")); !sp.Reel || sp.Encode == nil || !sp.Encode.Fixed {
		t.Errorf("OpenSpec = %+v, quería Reel con Encode fijo", sp)
	}
}

func TestReelRotoSeSalta(t *testing.T) {
	h := newReelHarness(t, "b.mp4")
	h.add(t, "a.mp4", "dead")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := h.start(ctx, func(*relay.Message) bool { return true })
	esperar(t, func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.frames["b.mp4"] > 3
	}, "frames de b")
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("run = %v, quería nil", err)
	}
	e, ok := h.hasEvent("url_source_reel_error")
	if !ok || !strings.Contains(e, "a.mp4") {
		t.Errorf("evento = %q (%v), quería url_source_reel_error con a.mp4", e, ok)
	}
}

func TestReelsTodosRotos(t *testing.T) {
	h := newReelHarness(t)
	h.add(t, "a.mp4", "dead")
	h.add(t, "b.mp4", "dead")
	done := h.start(context.Background(), func(*relay.Message) bool { return true })
	select {
	case err := <-done:
		if err != errNoReels {
			t.Fatalf("run = %v, quería errNoReels", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run no terminó")
	}
	if _, ok := h.hasEvent("url_source_reels_failed"); !ok {
		t.Error("falta el evento url_source_reels_failed")
	}
}

func TestReelsCarpetaVacia(t *testing.T) {
	h := newReelHarness(t)
	done := h.start(context.Background(), func(*relay.Message) bool { return true })
	if err := <-done; err != errNoReels {
		t.Fatalf("run = %v, quería errNoReels", err)
	}
	if _, ok := h.hasEvent("url_source_reels_failed"); !ok {
		t.Error("falta el evento url_source_reels_failed")
	}
}

func TestReelSinAudioPideSilencio(t *testing.T) {
	h := newReelHarness(t, "a.mp4", "b.mp4")
	a := filepath.Join(h.dir, "a.mp4")
	h.hasAud = func(p string) bool { return p != a }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := h.start(ctx, func(*relay.Message) bool { return true })
	esperar(t, func() bool { return len(h.playedList()) >= 2 }, "dos reels")
	cancel()
	<-done
	if !h.run.lastSpec(a).ReelSilent {
		t.Error("a.mp4 sin audio debía pedir ReelSilent")
	}
	if h.run.lastSpec(filepath.Join(h.dir, "b.mp4")).ReelSilent {
		t.Error("b.mp4 con audio no debía pedir ReelSilent")
	}
}

func TestReelCancelarMidReelDevuelveNilYRecogeFFmpeg(t *testing.T) {
	h := newReelHarness(t)
	h.add(t, "a.mp4", "ok") // no termina solo
	ctx, cancel := context.WithCancel(context.Background())
	done := h.start(ctx, func(*relay.Message) bool { return true })
	esperar(t, func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.frames["a.mp4"] > 2
	}, "frames")
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run = %v, quería nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("run no volvió tras cancelar")
	}
}

func TestReelEmitFalsoParaSinError(t *testing.T) {
	h := newReelHarness(t)
	h.add(t, "a.mp4", "ok")
	done := h.start(context.Background(), func(*relay.Message) bool { return false })
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run = %v, quería nil", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("run no volvió")
	}
}

// TestReelCanceladoNoAvisaError: al pasar al directo se cancela el reproductor, y el error
// de lectura que provoca la cancelación no es un reel roto.
func TestReelCanceladoNoAvisaError(t *testing.T) {
	// La carrera es entre ctx.Done y el error de lectura ya encolado: tras cancelar se
	// deja tiempo a que el lector encole el error, y se repite para que salga.
	for i := 0; i < 150; i++ {
		h := newReelHarness(t)
		h.add(t, "a.mp4", "mudo")
		ctx, cancel := context.WithCancel(context.Background())
		primero := true
		done := h.start(ctx, func(*relay.Message) bool {
			if primero {
				primero = false
				cancel()
				time.Sleep(5 * time.Millisecond)
			}
			return true
		})
		if err := <-done; err != nil {
			t.Fatalf("run = %v, quería nil", err)
		}
		cancel()
		if e, ok := h.hasEvent("url_source_reel_error"); ok {
			t.Fatalf("vuelta %d: evento %q tras cancelar", i, e)
		}
	}
}
