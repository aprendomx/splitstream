package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aprendomx/splitstream/internal/store"
)

func TestURLSourceDefaults(t *testing.T) {
	db := openTemp(t)
	s, err := db.URLSourceSettings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if s.StallSeconds != 12 || s.EndGraceSeconds != 180 || s.WaitMinutes != 30 || s.PollSeconds != 30 ||
		!s.ReturnToPrimary || s.MaxHeight != 1080 {
		t.Errorf("defaults = %+v", s)
	}
	if s.Transcode || s.VideoKbps != 0 || s.KeyframeSeconds != 2 {
		t.Errorf("video por defecto = copiar, auto, 2 s; es %+v", s)
	}
	if s.Sources == nil || len(s.Sources) != 0 {
		t.Errorf("sin fuentes debe ser una lista vacía, no nil: %#v", s.Sources)
	}
}

func valida() store.URLSourceSettings {
	return store.URLSourceSettings{StallSeconds: 15, EndGraceSeconds: 300, WaitMinutes: 20, PollSeconds: 20,
		ReturnToPrimary: false, MaxHeight: 720, Transcode: true, VideoKbps: 0, KeyframeSeconds: 2,
		AudioThresholdDB: -50, AudioMinMS: 2000, AudioMaxWaitMinutes: 5,
		Sources: []store.URLSource{
			{Name: " Gobierno de México ", URL: " https://www.youtube.com/@GobiernodeMexico/live "},
			{Name: "CEPROPIE", URL: "https://www.youtube.com/@cepropie/live"},
		}}
}

func TestSaveURLSourceGuardaEnOrdenYLimpia(t *testing.T) {
	db := openTemp(t)
	ctx := context.Background()
	s, err := db.SaveURLSourceSettings(ctx, valida())
	if err != nil {
		t.Fatal(err)
	}
	if s.StallSeconds != 15 || s.ReturnToPrimary || s.MaxHeight != 720 || len(s.Sources) != 2 ||
		!s.Transcode || s.KeyframeSeconds != 2 {
		t.Fatalf("guardado = %+v", s)
	}
	if s.Sources[0].Name != "Gobierno de México" || s.Sources[0].URL != "https://www.youtube.com/@GobiernodeMexico/live" {
		t.Errorf("no recortó los espacios: %+v", s.Sources[0])
	}

	// Guardar otra vez REEMPLAZA la lista, con el nuevo orden.
	v := valida()
	v.Sources = []store.URLSource{v.Sources[1], v.Sources[0], {URL: "rtmp://h/app/k"}}
	s, err = db.SaveURLSourceSettings(ctx, v)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Sources) != 3 || s.Sources[0].Name != "CEPROPIE" || s.Sources[2].URL != "rtmp://h/app/k" {
		t.Errorf("reemplazo = %+v", s.Sources)
	}
}

func TestSaveURLSourceValidaSinTocarNada(t *testing.T) {
	db := openTemp(t)
	ctx := context.Background()
	if _, err := db.SaveURLSourceSettings(ctx, valida()); err != nil {
		t.Fatal(err)
	}
	malos := map[string]func(*store.URLSourceSettings){
		"stall bajo":      func(s *store.URLSourceSettings) { s.StallSeconds = 2 },
		"gracia corta":    func(s *store.URLSourceSettings) { s.EndGraceSeconds = 5 },
		"espera negativa": func(s *store.URLSourceSettings) { s.WaitMinutes = -1 },
		"consulta rápida": func(s *store.URLSourceSettings) { s.PollSeconds = 1 },
		"altura absurda":  func(s *store.URLSourceSettings) { s.MaxHeight = 10 },
		"bitrate bajo":    func(s *store.URLSourceSettings) { s.VideoKbps = 100 },
		"clave cada 5 s":  func(s *store.URLSourceSettings) { s.KeyframeSeconds = 5 },
		"clave cada 0 s":  func(s *store.URLSourceSettings) { s.KeyframeSeconds = 0 },
		"sin url":         func(s *store.URLSourceSettings) { s.Sources[1].URL = "  " },
		"url enorme":      func(s *store.URLSourceSettings) { s.Sources[0].URL = "https://x/" + strings.Repeat("a", 3000) },
		"nombre largo":    func(s *store.URLSourceSettings) { s.Sources[0].Name = strings.Repeat("ñ", 81) },
		"demasiadas": func(s *store.URLSourceSettings) {
			for len(s.Sources) <= store.MaxURLSources {
				s.Sources = append(s.Sources, store.URLSource{URL: "https://x/y.m3u8"})
			}
		},
	}
	for nombre, romper := range malos {
		v := valida()
		romper(&v)
		if _, err := db.SaveURLSourceSettings(ctx, v); !errors.Is(err, store.ErrInvalidInput) {
			t.Errorf("%s: err = %v, quería ErrInvalidInput", nombre, err)
		}
	}
	s, _ := db.URLSourceSettings(ctx)
	if s.StallSeconds != 15 || len(s.Sources) != 2 {
		t.Errorf("un guardado inválido modificó la configuración: %+v", s)
	}
}

func TestAutoVideoKbps(t *testing.T) {
	for h, quiero := range map[int]int{360: 2500, 480: 2500, 720: 4500, 1080: 6800, 1440: 13000} {
		if got := store.AutoVideoKbps(h); got != quiero {
			t.Errorf("AutoVideoKbps(%d) = %d, quería %d", h, got, quiero)
		}
	}
}

func TestURLSourceReelsPorDefecto(t *testing.T) {
	db := openTemp(t)
	s, err := db.URLSourceSettings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if s.ReelsEnabled || s.AudioThresholdDB != -50 || s.AudioMinMS != 2000 || s.AudioMaxWaitMinutes != 5 {
		t.Errorf("reels por defecto = apagados, -50 dB, 2000 ms, 5 min; es %+v", s)
	}
}

func TestURLSourceReelsValidacion(t *testing.T) {
	db := openTemp(t)
	ctx := context.Background()
	casos := map[string]func(*store.URLSourceSettings){
		"umbral -91":         func(v *store.URLSourceSettings) { v.AudioThresholdDB = -91 },
		"umbral -9":          func(v *store.URLSourceSettings) { v.AudioThresholdDB = -9 },
		"audio mínimo 499":   func(v *store.URLSourceSettings) { v.AudioMinMS = 499 },
		"audio mínimo 10001": func(v *store.URLSourceSettings) { v.AudioMinMS = 10001 },
		"espera máxima 61":   func(v *store.URLSourceSettings) { v.AudioMaxWaitMinutes = 61 },
		"reels sin espera":   func(v *store.URLSourceSettings) { v.ReelsEnabled = true; v.WaitMinutes = 0 },
	}
	for nombre, mutar := range casos {
		v := valida()
		mutar(&v)
		if _, err := db.SaveURLSourceSettings(ctx, v); !errors.Is(err, store.ErrInvalidInput) {
			t.Errorf("%s: err = %v, quería ErrInvalidInput", nombre, err)
		}
	}
	for _, c := range []struct{ db, ms, min int }{{-90, 500, 0}, {-10, 10000, 60}} {
		v := valida()
		v.ReelsEnabled = true
		v.AudioThresholdDB, v.AudioMinMS, v.AudioMaxWaitMinutes = c.db, c.ms, c.min
		got, err := db.SaveURLSourceSettings(ctx, v)
		if err != nil {
			t.Fatalf("%+v: %v", c, err)
		}
		if !got.ReelsEnabled || got.AudioThresholdDB != c.db || got.AudioMinMS != c.ms || got.AudioMaxWaitMinutes != c.min {
			t.Errorf("%+v: se releyó %+v", c, got)
		}
	}
}
