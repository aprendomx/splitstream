package store_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/aprendomx/splitstream/internal/store"
)

func TestYtDlpCookiesSeGuardanCifradasYSeBorran(t *testing.T) {
	db := openTemp(t)
	ctx := context.Background()
	c := cipherDePrueba(t)

	if info, err := db.YtDlpCookiesInfo(ctx); err != nil || info != nil {
		t.Fatalf("sin cookies: info = %v, err = %v", info, err)
	}
	if datos, err := db.YtDlpCookies(ctx, c); err != nil || datos != nil {
		t.Fatalf("sin cookies: datos = %q, err = %v", datos, err)
	}

	secreto := []byte(".youtube.com\tTRUE\t/\tTRUE\t0\tSID\tvalor-secreto-123\n")
	info, err := db.SetYtDlpCookies(ctx, c, secreto, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if info.Total != 1 || info.YouTube != 1 || info.UploadedAt.IsZero() {
		t.Errorf("info = %+v", info)
	}
	got, err := db.YtDlpCookies(ctx, c)
	if err != nil || !bytes.Equal(got, secreto) {
		t.Fatalf("YtDlpCookies = %q, %v", got, err)
	}
	leida, err := db.YtDlpCookiesInfo(ctx)
	if err != nil || leida == nil || leida.YouTube != 1 {
		t.Fatalf("YtDlpCookiesInfo = %+v, %v", leida, err)
	}

	// Una segunda subida sustituye a la primera.
	if _, err := db.SetYtDlpCookies(ctx, c, []byte("otra"), 2, 1); err != nil {
		t.Fatal(err)
	}
	if got, _ := db.YtDlpCookies(ctx, c); string(got) != "otra" {
		t.Errorf("tras sustituir = %q", got)
	}

	if err := db.DeleteYtDlpCookies(ctx); err != nil {
		t.Fatal(err)
	}
	if info, _ := db.YtDlpCookiesInfo(ctx); info != nil {
		t.Errorf("tras borrar info = %+v", info)
	}
	if err := db.DeleteYtDlpCookies(ctx); err != nil {
		t.Errorf("borrar dos veces: %v", err)
	}
	if _, err := db.SetYtDlpCookies(ctx, c, nil, 0, 0); err == nil {
		t.Error("aceptó cookies vacías")
	}
}

// Las cookies no viajan en el respaldo: ni la fila ni sus bytes cifrados.
func TestBackupToDejaFueraLasCookies(t *testing.T) {
	db := openTemp(t)
	ctx := context.Background()
	c := cipherDePrueba(t)
	if err := db.Bootstrap(ctx, c); err != nil {
		t.Fatal(err)
	}
	datos := bytes.Repeat([]byte("x"), 8192)
	if _, err := db.SetYtDlpCookies(ctx, c, datos, 1, 1); err != nil {
		t.Fatal(err)
	}
	// Lo que hay que buscar en el archivo del respaldo es el texto cifrado tal como está
	// guardado: un DELETE sin más lo dejaría en una página libre.
	var cifrado []byte
	if err := db.SQL().QueryRowContext(ctx, `SELECT data_encrypted FROM ytdlp_cookies`).Scan(&cifrado); err != nil {
		t.Fatal(err)
	}

	copia := filepath.Join(t.TempDir(), "respaldo.db")
	if err := db.BackupTo(ctx, copia); err != nil {
		t.Fatal(err)
	}
	// Siguen en la base viva.
	if got, _ := db.YtDlpCookies(ctx, c); !bytes.Equal(got, datos) {
		t.Error("el respaldo borró las cookies de la base viva")
	}

	db2, err := store.Open(ctx, copia)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	if info, err := db2.YtDlpCookiesInfo(ctx); err != nil || info != nil {
		t.Errorf("el respaldo trae cookies: %+v, %v", info, err)
	}
	if got, err := db2.YtDlpCookies(ctx, c); err != nil || got != nil {
		t.Errorf("el respaldo trae cookies: %d bytes, %v", len(got), err)
	}
	crudo, err := os.ReadFile(copia)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(crudo, cifrado[:64]) {
		t.Error("los bytes cifrados de las cookies siguen en el archivo del respaldo")
	}
}
