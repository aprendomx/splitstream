package config

import (
	"os"
	"path/filepath"
	"strings"
)

// carpetasHabituales son donde los gestores de paquetes dejan ffmpeg, yt-dlp y deno.
// /opt/homebrew es Homebrew en Apple Silicon; /usr/local, Homebrew en Intel y lo que se
// instala a mano en Linux.
var carpetasHabituales = []string{"/opt/homebrew/bin", "/opt/homebrew/sbin", "/usr/local/bin"}

// CompletarPATH agrega al final del PATH las carpetas habituales que existan y falten.
//
// Un servicio no hereda el PATH de la Terminal: `brew services` (launchd) y systemd lo
// arrancan con uno mínimo, /usr/bin:/bin:/usr/sbin:/sbin. Desde la Terminal, splitstream
// encontraba ffmpeg; como servicio de Homebrew, la fuente por URL decía «el servidor no
// encuentra ffmpeg» con ffmpeg instalado con el mismo Homebrew. Y no basta con indicar la
// ruta de ffmpeg y de yt-dlp: yt-dlp busca deno en el PATH que hereda de splitstream, y sin
// deno YouTube le da menos formatos.
//
// Se agregan al final para no cambiar a qué ejecutable apunta un PATH que alguien ya
// configuró. Devuelve las carpetas agregadas, para dejarlo en el log.
func CompletarPATH(getenv func(string) string, setenv func(string, string) error, existe func(string) bool) []string {
	actual := getenv("PATH")
	tiene := map[string]bool{}
	for _, p := range filepath.SplitList(actual) {
		tiene[filepath.Clean(p)] = true
	}
	var agregadas []string
	for _, c := range carpetasHabituales {
		if !tiene[c] && existe(c) {
			agregadas = append(agregadas, c)
		}
	}
	if len(agregadas) == 0 {
		return nil
	}
	partes := []string{}
	if actual != "" {
		partes = append(partes, actual)
	}
	partes = append(partes, agregadas...)
	if err := setenv("PATH", strings.Join(partes, string(os.PathListSeparator))); err != nil {
		return nil
	}
	return agregadas
}

// EsCarpeta dice si p existe y es una carpeta. Es el «existe» de CompletarPATH en
// producción.
func EsCarpeta(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}
