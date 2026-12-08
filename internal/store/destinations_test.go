package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/aprendomx/splitstream/internal/crypto"
	"github.com/aprendomx/splitstream/internal/store"
)

func newDest(name string) store.NewDestination {
	return store.NewDestination{
		Name:     name,
		Platform: store.PlatformYouTube,
		RTMPURL:  "rtmp://a.rtmp.youtube.com/live2",
		Key:      crypto.Secret("abcd-efgh-ijkl-8765"),
		Enabled:  true,
	}
}

func TestCreateDestinationStoresKeyEncrypted(t *testing.T) {
	db, c := bootstrapped(t)
	ctx := context.Background()

	got, err := db.CreateDestination(ctx, c, newDest("YouTube"))
	if err != nil {
		t.Fatalf("CreateDestination: %v", err)
	}
	if got.ID == 0 {
		t.Error("CreateDestination no asignó ID")
	}
	if got.KeyMask != "••••8765" {
		t.Errorf("KeyMask = %q, quería \"••••8765\"", got.KeyMask)
	}

	var blob []byte
	if err := db.SQL().QueryRowContext(ctx,
		`SELECT stream_key_encrypted FROM destinations WHERE id = ?`, got.ID).Scan(&blob); err != nil {
		t.Fatalf("select: %v", err)
	}
	if strings.Contains(string(blob), "abcd-efgh") {
		t.Error("la clave del destino está en claro en la base")
	}
}

// Destination es lo que la fase 4 serializará en una respuesta de API. El comentario
// del tipo promete que serializarlo nunca puede filtrar la clave; este test lo
// convierte en invariante.
func TestDestinationDoesNotLeakKeyAsJSON(t *testing.T) {
	db, c := bootstrapped(t)
	ctx := context.Background()

	dest, err := db.CreateDestination(ctx, c, newDest("YouTube"))
	if err != nil {
		t.Fatalf("CreateDestination: %v", err)
	}

	blob, err := json.Marshal(dest)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if strings.Contains(string(blob), "abcd-efgh") {
		t.Errorf("Destination filtró la clave al serializarse: %s", blob)
	}

	list, err := db.ListDestinations(ctx)
	if err != nil {
		t.Fatalf("ListDestinations: %v", err)
	}
	blob, err = json.Marshal(list)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if strings.Contains(string(blob), "abcd-efgh") {
		t.Errorf("el listado filtró la clave al serializarse: %s", blob)
	}
}

func TestRevealDestinationKey(t *testing.T) {
	db, c := bootstrapped(t)
	ctx := context.Background()

	created, err := db.CreateDestination(ctx, c, newDest("YouTube"))
	if err != nil {
		t.Fatalf("CreateDestination: %v", err)
	}

	key, err := db.RevealDestinationKey(ctx, c, created.ID)
	if err != nil {
		t.Fatalf("RevealDestinationKey: %v", err)
	}
	if key.Reveal() != "abcd-efgh-ijkl-8765" {
		t.Errorf("clave revelada = %q", key.Reveal())
	}
}

func TestRevealDestinationKeyNotFound(t *testing.T) {
	db, c := bootstrapped(t)
	_, err := db.RevealDestinationKey(context.Background(), c, 999)
	if !errors.Is(err, store.ErrDestinationNotFound) {
		t.Fatalf("err = %v, quería ErrDestinationNotFound", err)
	}
}

func TestCreateDestinationRejectsUnknownPlatform(t *testing.T) {
	db, c := bootstrapped(t)
	in := newDest("Raro")
	in.Platform = "vimeo"
	if _, err := db.CreateDestination(context.Background(), c, in); err == nil {
		t.Fatal("quería error con una plataforma desconocida")
	}
}

func TestCreateDestinationAssignsIncreasingSortOrder(t *testing.T) {
	db, c := bootstrapped(t)
	ctx := context.Background()

	first, err := db.CreateDestination(ctx, c, newDest("A"))
	if err != nil {
		t.Fatalf("CreateDestination: %v", err)
	}
	second, err := db.CreateDestination(ctx, c, newDest("B"))
	if err != nil {
		t.Fatalf("CreateDestination: %v", err)
	}
	if second.SortOrder <= first.SortOrder {
		t.Errorf("sort_order = %d y %d, el segundo debería ser mayor", first.SortOrder, second.SortOrder)
	}
}

func TestListDestinationsOrderedBySortOrder(t *testing.T) {
	db, c := bootstrapped(t)
	ctx := context.Background()

	for _, name := range []string{"A", "B", "C"} {
		if _, err := db.CreateDestination(ctx, c, newDest(name)); err != nil {
			t.Fatalf("CreateDestination %s: %v", name, err)
		}
	}

	list, err := db.ListDestinations(ctx)
	if err != nil {
		t.Fatalf("ListDestinations: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("len = %d, quería 3", len(list))
	}
	for i, want := range []string{"A", "B", "C"} {
		if list[i].Name != want {
			t.Errorf("posición %d = %q, quería %q", i, list[i].Name, want)
		}
		if list[i].KeyMask != "••••8765" {
			t.Errorf("posición %d: KeyMask = %q", i, list[i].KeyMask)
		}
	}
}

func TestReorderDestinations(t *testing.T) {
	db, c := bootstrapped(t)
	ctx := context.Background()

	var ids []int64
	for _, name := range []string{"A", "B", "C"} {
		d, err := db.CreateDestination(ctx, c, newDest(name))
		if err != nil {
			t.Fatalf("CreateDestination: %v", err)
		}
		ids = append(ids, d.ID)
	}

	// C, A, B
	if err := db.ReorderDestinations(ctx, []int64{ids[2], ids[0], ids[1]}); err != nil {
		t.Fatalf("ReorderDestinations: %v", err)
	}

	list, err := db.ListDestinations(ctx)
	if err != nil {
		t.Fatalf("ListDestinations: %v", err)
	}
	for i, want := range []string{"C", "A", "B"} {
		if list[i].Name != want {
			t.Errorf("posición %d = %q, quería %q", i, list[i].Name, want)
		}
	}
}

func TestReorderDestinationsRejectsDuplicateIDs(t *testing.T) {
	db, c := bootstrapped(t)
	ctx := context.Background()

	var ids []int64
	for _, name := range []string{"A", "B", "C"} {
		d, err := db.CreateDestination(ctx, c, newDest(name))
		if err != nil {
			t.Fatalf("CreateDestination: %v", err)
		}
		ids = append(ids, d.ID)
	}

	// Longitud correcta (3), pero repite A y omite C.
	if err := db.ReorderDestinations(ctx, []int64{ids[0], ids[0], ids[1]}); err == nil {
		t.Fatal("quería error: la lista repite un id y omite otro")
	}

	// Nada debe haber cambiado: la transacción no se comiteó.
	list, err := db.ListDestinations(ctx)
	if err != nil {
		t.Fatalf("ListDestinations: %v", err)
	}
	for i, want := range []string{"A", "B", "C"} {
		if list[i].Name != want {
			t.Errorf("posición %d = %q, quería %q: un reorden inválido no debe modificar nada", i, list[i].Name, want)
		}
	}
	seen := map[int]bool{}
	for _, dest := range list {
		if seen[dest.SortOrder] {
			t.Errorf("sort_order duplicado: %d", dest.SortOrder)
		}
		seen[dest.SortOrder] = true
	}
}

func TestReorderDestinationsRejectsIncompleteList(t *testing.T) {
	db, c := bootstrapped(t)
	ctx := context.Background()

	a, err := db.CreateDestination(ctx, c, newDest("A"))
	if err != nil {
		t.Fatalf("CreateDestination: %v", err)
	}
	if _, err := db.CreateDestination(ctx, c, newDest("B")); err != nil {
		t.Fatalf("CreateDestination: %v", err)
	}

	if err := db.ReorderDestinations(ctx, []int64{a.ID}); err == nil {
		t.Fatal("quería error: la lista no incluye todos los destinos")
	}
}

func TestUpdateDestinationPatchesOnlyGivenFields(t *testing.T) {
	db, c := bootstrapped(t)
	ctx := context.Background()

	created, err := db.CreateDestination(ctx, c, newDest("Antes"))
	if err != nil {
		t.Fatalf("CreateDestination: %v", err)
	}

	name := "Después"
	updated, err := db.UpdateDestination(ctx, c, created.ID, store.DestinationPatch{Name: &name})
	if err != nil {
		t.Fatalf("UpdateDestination: %v", err)
	}
	if updated.Name != "Después" {
		t.Errorf("Name = %q", updated.Name)
	}
	if updated.RTMPURL != created.RTMPURL {
		t.Errorf("RTMPURL cambió sin pedirlo: %q", updated.RTMPURL)
	}

	key, err := db.RevealDestinationKey(ctx, c, created.ID)
	if err != nil {
		t.Fatalf("RevealDestinationKey: %v", err)
	}
	if key.Reveal() != "abcd-efgh-ijkl-8765" {
		t.Error("la clave cambió sin pedirlo")
	}
}

func TestUpdateDestinationReplacesKey(t *testing.T) {
	db, c := bootstrapped(t)
	ctx := context.Background()

	created, err := db.CreateDestination(ctx, c, newDest("YouTube"))
	if err != nil {
		t.Fatalf("CreateDestination: %v", err)
	}

	nueva := crypto.Secret("zzzz-yyyy-xxxx-4321")
	updated, err := db.UpdateDestination(ctx, c, created.ID, store.DestinationPatch{Key: &nueva})
	if err != nil {
		t.Fatalf("UpdateDestination: %v", err)
	}
	if updated.KeyMask != "••••4321" {
		t.Errorf("KeyMask = %q, quería \"••••4321\"", updated.KeyMask)
	}

	key, err := db.RevealDestinationKey(ctx, c, created.ID)
	if err != nil {
		t.Fatalf("RevealDestinationKey: %v", err)
	}
	if key.Reveal() != "zzzz-yyyy-xxxx-4321" {
		t.Errorf("clave = %q", key.Reveal())
	}
}

func TestUpdateDestinationNotFound(t *testing.T) {
	db, c := bootstrapped(t)
	name := "x"
	_, err := db.UpdateDestination(context.Background(), c, 999, store.DestinationPatch{Name: &name})
	if !errors.Is(err, store.ErrDestinationNotFound) {
		t.Fatalf("err = %v, quería ErrDestinationNotFound", err)
	}
}

func TestDeleteDestination(t *testing.T) {
	db, c := bootstrapped(t)
	ctx := context.Background()

	created, err := db.CreateDestination(ctx, c, newDest("A"))
	if err != nil {
		t.Fatalf("CreateDestination: %v", err)
	}
	if err := db.DeleteDestination(ctx, created.ID); err != nil {
		t.Fatalf("DeleteDestination: %v", err)
	}

	list, err := db.ListDestinations(ctx)
	if err != nil {
		t.Fatalf("ListDestinations: %v", err)
	}
	if len(list) != 0 {
		t.Errorf("quedaron %d destinos", len(list))
	}

	if err := db.DeleteDestination(ctx, created.ID); !errors.Is(err, store.ErrDestinationNotFound) {
		t.Fatalf("segundo delete = %v, quería ErrDestinationNotFound", err)
	}
}

func TestCreateDestinationRejectsBadURL(t *testing.T) {
	db, c := bootstrapped(t)
	ctx := context.Background()

	for _, bad := range []string{
		"http://example.com/live",
		"https://example.com/live",
		"example.com/live",
		"rtmp://",
		"rtmp:///live",
		"rtmp://example.com",
		"",
	} {
		in := newDest("Malo")
		in.RTMPURL = bad
		if _, err := db.CreateDestination(ctx, c, in); !errors.Is(err, store.ErrInvalidDestinationURL) {
			t.Errorf("CreateDestination con %q = %v, quería ErrInvalidDestinationURL", bad, err)
		}
	}
}

func TestCreateDestinationAcceptsRTMPAndRTMPS(t *testing.T) {
	db, c := bootstrapped(t)
	ctx := context.Background()

	for _, good := range []string{
		"rtmp://a.rtmp.youtube.com/live2",
		"rtmps://live-api-s.facebook.com:443/rtmp/",
		"rtmp://example.com/live/sub",
	} {
		in := newDest("Bueno")
		in.RTMPURL = good
		if _, err := db.CreateDestination(ctx, c, in); err != nil {
			t.Errorf("CreateDestination con %q = %v, quería nil", good, err)
		}
	}
}

func TestUpdateDestinationRejectsBadURL(t *testing.T) {
	db, c := bootstrapped(t)
	ctx := context.Background()

	d, err := db.CreateDestination(ctx, c, newDest("YouTube"))
	if err != nil {
		t.Fatalf("CreateDestination: %v", err)
	}
	bad := "http://example.com/live"
	if _, err := db.UpdateDestination(ctx, c, d.ID, store.DestinationPatch{RTMPURL: &bad}); !errors.Is(err, store.ErrInvalidDestinationURL) {
		t.Errorf("UpdateDestination con esquema malo = %v, quería ErrInvalidDestinationURL", err)
	}
}

// TestRevealDestinationKeyAlwaysAudits fija el invariante del spec §15.5: no hay forma de
// revelar una clave por la API sin dejar rastro, porque el evento se escribe en la misma
// transacción que el descifrado. Antes esto era un comentario pidiendo al llamante que
// registrara el evento, y un comentario no es un invariante.
func TestRevealDestinationKeyAlwaysAudits(t *testing.T) {
	ctx := context.Background()
	db := openTemp(t)
	c := testCipher(t, 1)

	in := newDest("yt")
	in.Key = crypto.Secret("clave-secreta")
	dest, err := db.CreateDestination(ctx, c, in)
	if err != nil {
		t.Fatalf("CreateDestination: %v", err)
	}

	got, err := db.RevealDestinationKey(ctx, c, dest.ID)
	if err != nil {
		t.Fatalf("RevealDestinationKey: %v", err)
	}
	if got.Reveal() != "clave-secreta" {
		t.Errorf("la clave revelada no es la guardada: %q", got.Reveal())
	}

	revelados := eventosDeClase(t, db, "key_revealed")
	if len(revelados) != 1 {
		t.Fatalf("eventos key_revealed = %d, quería 1", len(revelados))
	}
	ev := revelados[0]
	if ev.DestinationID == nil || *ev.DestinationID != dest.ID {
		t.Errorf("el evento no apunta al destino: %+v", ev)
	}
	if ev.Level != store.LevelWarn {
		t.Errorf("level = %q, quería warn: revelar una clave no es rutina", ev.Level)
	}
	if strings.Contains(ev.Message, "clave-secreta") {
		t.Error("el evento de auditoría lleva la clave en claro dentro")
	}
}

// TestDestinationKeyForRelayDoesNotAudit: el motor lee la clave en cada sesión y por cada
// destino. Si eso auditara, el log se llenaría de ruido y taparía justo lo que la
// auditoría existe para hacer visible.
func TestDestinationKeyForRelayDoesNotAudit(t *testing.T) {
	ctx := context.Background()
	db := openTemp(t)
	c := testCipher(t, 1)

	in := newDest("yt")
	in.Key = crypto.Secret("clave-secreta")
	dest, err := db.CreateDestination(ctx, c, in)
	if err != nil {
		t.Fatalf("CreateDestination: %v", err)
	}

	for i := 0; i < 3; i++ {
		got, err := db.DestinationKeyForRelay(ctx, c, dest.ID)
		if err != nil {
			t.Fatalf("DestinationKeyForRelay: %v", err)
		}
		if got.Reveal() != "clave-secreta" {
			t.Fatalf("la clave leída no es la guardada: %q", got.Reveal())
		}
	}

	if n := len(eventosDeClase(t, db, "key_revealed")); n != 0 {
		t.Errorf("la lectura del motor generó %d eventos de auditoría", n)
	}
}

// TestRevealDestinationKeyMissingIDDoesNotAudit: un id que no existe no debe dejar un
// evento de revelado, porque no se reveló nada. La transacción entera se deshace.
func TestRevealDestinationKeyMissingIDDoesNotAudit(t *testing.T) {
	ctx := context.Background()
	db := openTemp(t)
	c := testCipher(t, 1)

	if _, err := db.RevealDestinationKey(ctx, c, 9999); !errors.Is(err, store.ErrDestinationNotFound) {
		t.Fatalf("err = %v, quería ErrDestinationNotFound", err)
	}

	if n := len(eventosDeClase(t, db, "key_revealed")); n != 0 {
		t.Errorf("se auditaron %d revelados que no ocurrieron", n)
	}
}

// TestDestinationKeyForRelayMissingID: el motor también tiene que enterarse de que el
// destino desapareció, con el mismo error que antes.
func TestDestinationKeyForRelayMissingID(t *testing.T) {
	ctx := context.Background()
	db := openTemp(t)

	if _, err := db.DestinationKeyForRelay(ctx, testCipher(t, 1), 9999); !errors.Is(err, store.ErrDestinationNotFound) {
		t.Errorf("err = %v, quería ErrDestinationNotFound", err)
	}
}

// eventosDeClase filtra el log persistente por kind.
func eventosDeClase(t *testing.T, db *store.DB, kind string) []store.Event {
	t.Helper()
	eventos, err := db.RecentEvents(context.Background(), 100)
	if err != nil {
		t.Fatalf("RecentEvents: %v", err)
	}
	var out []store.Event
	for _, e := range eventos {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

func TestDestinoConnectOn(t *testing.T) {
	db, c := bootstrapped(t)
	ctx := context.Background()

	a, err := db.CreateDestination(ctx, c, newDest("A"))
	if err != nil {
		t.Fatal(err)
	}
	if a.ConnectOn != store.ConnectOnStart {
		t.Errorf("sin ConnectOn debe ser start, es %q", a.ConnectOn)
	}
	nd := newDest("B")
	nd.ConnectOn = store.ConnectOnAudio
	b, err := db.CreateDestination(ctx, c, nd)
	if err != nil {
		t.Fatal(err)
	}
	if b.ConnectOn != store.ConnectOnAudio {
		t.Errorf("crear con audio: es %q", b.ConnectOn)
	}
	got, err := db.DestinationByID(ctx, b.ID)
	if err != nil || got.ConnectOn != store.ConnectOnAudio {
		t.Errorf("DestinationByID = %+v, %v", got, err)
	}
	lista, err := db.ListDestinations(ctx)
	if err != nil || len(lista) != 2 || lista[0].ConnectOn != store.ConnectOnStart || lista[1].ConnectOn != store.ConnectOnAudio {
		t.Errorf("ListDestinations = %+v, %v", lista, err)
	}

	inicio := store.ConnectOnStart
	got, err = db.UpdateDestination(ctx, c, b.ID, store.DestinationPatch{ConnectOn: &inicio})
	if err != nil || got.ConnectOn != store.ConnectOnStart {
		t.Errorf("patch a start = %+v, %v", got, err)
	}
	luego := store.ConnectOn("luego")
	if _, err := db.UpdateDestination(ctx, c, b.ID, store.DestinationPatch{ConnectOn: &luego}); !errors.Is(err, store.ErrInvalidInput) {
		t.Errorf("patch inválido: err = %v", err)
	}
	nd = newDest("C")
	nd.ConnectOn = "luego"
	if _, err := db.CreateDestination(ctx, c, nd); !errors.Is(err, store.ErrInvalidInput) {
		t.Errorf("crear inválido: err = %v", err)
	}

	audio := store.ConnectOnAudio
	if _, err := db.UpdateDestination(ctx, c, a.ID, store.DestinationPatch{ConnectOn: &audio}); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteDestination(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.SQL().QueryRowContext(ctx,
		`SELECT count(*) FROM destination_connect WHERE destination_id = ?`, a.ID).Scan(&n); err != nil || n != 0 {
		t.Errorf("la fila de destination_connect debe borrarse en cascada: n=%d err=%v", n, err)
	}
}
