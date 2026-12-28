package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
)

// BackupTo escribe una copia consistente de la base en path.
//
// Usa VACUUM INTO y no una copia del archivo: en modo WAL, parte de los datos puede
// estar todavía en el -wal, y copiar solo el .db da un archivo que abre pero al que le
// faltan las últimas escrituras. Escribe a un temporal y renombra, para que un fallo a
// medias no deje un respaldo truncado con nombre de bueno.
func (d *DB) BackupTo(ctx context.Context, path string) error {
	if _, ok := d.ex.(*sql.Tx); ok {
		return errors.New("respaldar: no se puede dentro de una transacción")
	}
	tmp := path + ".tmp"
	_ = os.Remove(tmp)
	if _, err := d.ex.ExecContext(ctx, `VACUUM INTO ?`, tmp); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("respaldar: %w", err)
	}
	if err := quitarDelRespaldo(ctx, tmp); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("respaldar: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("respaldar: %w", err)
	}
	return nil
}

// quitarDelRespaldo borra de la copia lo que no debe viajar en un respaldo: las cookies de
// YouTube. Dan acceso a una cuenta, un respaldo se comparte con facilidad y volver a
// exportarlas cuesta dos minutos. secure_delete sobrescribe las páginas liberadas, y el
// VACUUM final las saca del archivo.
func quitarDelRespaldo(ctx context.Context, ruta string) error {
	copia, err := sql.Open("sqlite", ruta)
	if err != nil {
		return err
	}
	defer copia.Close()
	// El PRAGMA vale por conexión: con una sola, el DELETE corre en la misma.
	copia.SetMaxOpenConns(1)
	for _, q := range []string{
		`PRAGMA secure_delete = ON`,
		`DELETE FROM ytdlp_cookies`,
		`VACUUM`,
	} {
		if _, err := copia.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("limpiar la copia: %w", err)
		}
	}
	return nil
}
