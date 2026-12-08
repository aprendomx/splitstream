package pull

import (
	"bytes"
	"encoding/binary"
	"io"

	"github.com/aprendomx/splitstream/internal/flv"
)

// flvWriter arma un FLV a mano para los tests: cabecera, tags y PreviousTagSize.
type flvWriter struct {
	w io.Writer
	// marca, si no es 0, se añade al final de cada frame de vídeo seguida del timestamp de
	// entrada (4 bytes): así los tests reconocen de dónde viene cada frame.
	marca byte
}

func newFLVWriter(w io.Writer) *flvWriter {
	_, _ = w.Write([]byte{'F', 'L', 'V', 1, 0x05, 0, 0, 0, 9, 0, 0, 0, 0})
	return &flvWriter{w: w}
}

func (f *flvWriter) tag(tipo byte, ts uint32, body []byte) error {
	var h [11]byte
	h[0] = tipo
	h[1], h[2], h[3] = byte(len(body)>>16), byte(len(body)>>8), byte(len(body))
	h[4], h[5], h[6] = byte(ts>>16), byte(ts>>8), byte(ts)
	h[7] = byte(ts >> 24)
	if _, err := f.w.Write(h[:]); err != nil {
		return err
	}
	if _, err := f.w.Write(body); err != nil {
		return err
	}
	var p [4]byte
	binary.BigEndian.PutUint32(p[:], uint32(11+len(body)))
	_, err := f.w.Write(p[:])
	return err
}

// avcC mínimo y válido para InspectVideo: no se decodifica en estos tests.
var testAVCC = []byte{1, 0x64, 0, 0x1f, 0xff, 0xe0, 0x00}

// preamble escribe lo que ffmpeg escribe al empezar: onMetaData y los dos sequence
// headers, con ts 0.
func (f *flvWriter) preamble() error {
	meta, _ := flv.OnMetaData(flv.Meta{Width: 1280, Height: 720, Framerate: 30, Encoder: "test"})
	if err := f.tag(tagScript, 0, meta); err != nil {
		return err
	}
	if err := f.tag(tagVideo, 0, flv.WrapVideoSeqHeader(testAVCC)); err != nil {
		return err
	}
	return f.tag(tagAudio, 0, flv.WrapAudioSeqHeader([]byte{0x12, 0x10}))
}

// frame escribe un frame de video (keyframe cada 30) y uno de audio en ts.
func (f *flvWriter) frame(n int, ts uint32) error {
	nalu := []byte{0, 0, 0, 1, 0x65}
	if f.marca != 0 {
		nalu = append(nalu, f.marca, byte(ts>>24), byte(ts>>16), byte(ts>>8), byte(ts))
	}
	if err := f.tag(tagVideo, ts, flv.WrapVideo(nalu, n%30 == 0)); err != nil {
		return err
	}
	return f.tag(tagAudio, ts, flv.WrapAudio([]byte{0x21, 0x10}))
}

func flvBytes(frames int) []byte {
	var b bytes.Buffer
	w := newFLVWriter(&b)
	_ = w.preamble()
	for i := 0; i < frames; i++ {
		_ = w.frame(i, uint32(i*33))
	}
	return b.Bytes()
}
