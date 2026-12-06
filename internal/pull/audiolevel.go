package pull

import (
	"bytes"
	"math"
	"regexp"
	"strconv"
	"sync"
	"time"
)

// AudioLevel es una medición del nivel del audio del directo: el nivel RMS de una ventana
// de 100 ms y el instante (reloj de ffmpeg) en que empieza.
type AudioLevel struct {
	PTS time.Duration
	// RMSdB es el nivel RMS en dB. El silencio digital es math.Inf(-1).
	RMSdB float64
}

// audioLevelOutput es la segunda salida de ffmpeg: mide sin producir archivo. Ventanas de
// 100 ms exactas (asetnsamples con relleno desactivado) y un nivel RMS por ventana.
func audioLevelOutput(audioMap string) []string {
	return []string{"-map", audioMap,
		"-af", "aresample=48000,asetnsamples=n=4800:p=0,astats=metadata=1:reset=1," +
			"ametadata=print:key=lavfi.astats.Overall.RMS_level",
		"-f", "null", "-"}
}

var (
	reLevelPTS = regexp.MustCompile(`pts_time:(-?[0-9.]+)`)
	reLevelRMS = regexp.MustCompile(`lavfi\.astats\.Overall\.RMS_level=(\S+)`)
)

// levelParser es el io.Writer del stderr de ffmpeg cuando se mide el audio: extrae los
// pares pts_time / RMS_level de ametadata=print y llama a on; el resto de líneas va a
// tail, para que los errores de ffmpeg se sigan explicando igual.
type levelParser struct {
	on   func(AudioLevel)
	tail *tailBuffer

	mu      sync.Mutex
	partial []byte
	pts     time.Duration
	havePTS bool
}

func (p *levelParser) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.partial = append(p.partial, b...)
	for {
		i := bytes.IndexByte(p.partial, '\n')
		if i < 0 {
			break
		}
		p.line(p.partial[:i+1])
		p.partial = p.partial[i+1:]
	}
	// Una línea sin salto que crece sin parar no es de ametadata: a tail, sin retenerla.
	if len(p.partial) > 4096 {
		_, _ = p.tail.Write(p.partial)
		p.partial = nil
	}
	return len(b), nil
}

func (p *levelParser) line(l []byte) {
	if m := reLevelPTS.FindSubmatch(l); m != nil {
		if s, err := strconv.ParseFloat(string(m[1]), 64); err == nil {
			p.pts = time.Duration(s * float64(time.Second))
			p.havePTS = true
			return
		}
	}
	if m := reLevelRMS.FindSubmatch(l); m != nil && p.havePTS {
		db, err := strconv.ParseFloat(string(m[1]), 64)
		if string(m[1]) == "-inf" {
			db, err = math.Inf(-1), nil
		}
		if err == nil {
			p.havePTS = false
			if p.on != nil {
				p.on(AudioLevel{PTS: p.pts, RMSdB: db})
			}
			return
		}
	}
	_, _ = p.tail.Write(l)
}

// ptsToFLV pasa el reloj de la medición al de los timestamps FLV de entrada (antes de
// timeline): ancla el primer nivel recibido (firstPTS) al primer timestamp FLV de audio
// (firstFLV) y suma la diferencia. Lo anterior al ancla se queda en firstFLV.
func ptsToFLV(pts, firstPTS time.Duration, firstFLV uint32) uint32 {
	if pts <= firstPTS {
		return firstFLV
	}
	return firstFLV + uint32((pts-firstPTS)/time.Millisecond)
}
