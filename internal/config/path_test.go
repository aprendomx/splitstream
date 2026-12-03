package config

import (
	"errors"
	"reflect"
	"testing"
)

func TestCompletarPATHConElDeUnServicio(t *testing.T) {
	env := map[string]string{"PATH": "/usr/bin:/bin:/usr/sbin:/sbin"} // el de launchd/systemd
	existen := map[string]bool{"/opt/homebrew/bin": true, "/opt/homebrew/sbin": true}
	got := CompletarPATH(
		func(k string) string { return env[k] },
		func(k, v string) error { env[k] = v; return nil },
		func(p string) bool { return existen[p] })
	if !reflect.DeepEqual(got, []string{"/opt/homebrew/bin", "/opt/homebrew/sbin"}) {
		t.Errorf("agregadas = %v", got)
	}
	// Al final: lo que ya estaba conserva su prioridad.
	if want := "/usr/bin:/bin:/usr/sbin:/sbin:/opt/homebrew/bin:/opt/homebrew/sbin"; env["PATH"] != want {
		t.Errorf("PATH = %q, quería %q", env["PATH"], want)
	}
}

func TestCompletarPATHNoDuplicaNiInventa(t *testing.T) {
	env := map[string]string{"PATH": "/opt/homebrew/bin/:/usr/bin"} // ya está (con barra final)
	llamadas := 0
	got := CompletarPATH(
		func(k string) string { return env[k] },
		func(k, v string) error { llamadas++; env[k] = v; return nil },
		func(p string) bool { return p == "/opt/homebrew/bin" }) // /usr/local/bin no existe
	if got != nil || llamadas != 0 {
		t.Errorf("agregadas = %v, setenv llamado %d veces; no había nada que agregar", got, llamadas)
	}
}

func TestCompletarPATHVacioYFalloDeSetenv(t *testing.T) {
	env := map[string]string{}
	got := CompletarPATH(func(k string) string { return env[k] },
		func(k, v string) error { env[k] = v; return nil },
		func(p string) bool { return p == "/usr/local/bin" })
	if env["PATH"] != "/usr/local/bin" || len(got) != 1 {
		t.Errorf("PATH vacío → %q (%v)", env["PATH"], got)
	}
	got = CompletarPATH(func(string) string { return "/usr/bin" },
		func(string, string) error { return errors.New("no") },
		func(string) bool { return true })
	if got != nil {
		t.Errorf("si setenv falla no debe decir que agregó: %v", got)
	}
}
