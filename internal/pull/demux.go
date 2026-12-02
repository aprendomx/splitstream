package pull

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/aprendomx/splitstream/internal/flv"
	"github.com/aprendomx/splitstream/internal/relay"
)

// Tipos de tag FLV (especificación FLV v10, anexo E.4.1).
const (
	tagAudio  = 8
	tagVideo  = 9
	tagScript = 18
)

// maxTagSize acota el cuerpo de un tag. El campo DataSize tiene 24 bits (16 MiB), y un
// keyframe 4K de bitrate alto no pasa de unos cientos de KiB: un tamaño mayor solo sale
// de un flujo corrupto, y reservarlo sería regalarle memoria.
const maxTagSize = 8 << 20

var errNotFLV = errors.New("la salida de ffmpeg no es FLV")

// demuxer lee el FLV que ffmpeg escribe por stdout y lo convierte en relay.Message, los
// mismos que la ingesta RTMP entrega al motor. Los cuerpos de tag FLV y los payloads de
// los mensajes RTMP son idénticos (el formato de RTMP se diseñó sobre FLV), así que no
// hay nada que traducir: solo hay que quitar la cabecera de 11 bytes de cada tag.
type demuxer struct {
	r      *bufio.Reader
	header bool
}

func newDemuxer(r io.Reader) *demuxer {
	return &demuxer{r: bufio.NewReaderSize(r, 64<<10)}
}

// next devuelve el siguiente mensaje de media. Los tags de tipos desconocidos se saltan;
// io.EOF significa que ffmpeg cerró la salida limpiamente.
func (d *demuxer) next() (*relay.Message, error) {
	if !d.header {
		if err := d.readHeader(); err != nil {
			return nil, err
		}
		d.header = true
	}
	for {
		var h [11]byte
		if _, err := io.ReadFull(d.r, h[:]); err != nil {
			if errors.Is(err, io.ErrUnexpectedEOF) {
				return nil, io.EOF // ffmpeg murió a mitad de tag: para el llamante es un fin
			}
			return nil, err
		}
		tipo := h[0] & 0x1f // los 3 bits altos son reservado + filtro (cifrado)
		size := int(h[1])<<16 | int(h[2])<<8 | int(h[3])
		// El timestamp son 24 bits más un byte de extensión que va DELANTE como bits altos.
		ts := uint32(h[7])<<24 | uint32(h[4])<<16 | uint32(h[5])<<8 | uint32(h[6])
		if size > maxTagSize {
			return nil, fmt.Errorf("tag FLV de %d bytes: flujo corrupto", size)
		}
		body := make([]byte, size)
		if _, err := io.ReadFull(d.r, body); err != nil {
			return nil, io.EOF
		}
		// PreviousTagSize: 4 bytes que no aportan nada al leer en orden.
		if _, err := d.r.Discard(4); err != nil {
			return nil, io.EOF
		}
		if h[0]&0x20 != 0 || size == 0 {
			continue // tag cifrado o vacío: nada que reenviar
		}
		switch tipo {
		case tagVideo:
			info, err := flv.InspectVideo(body)
			if err != nil {
				continue
			}
			return &relay.Message{Kind: relay.KindVideo, Timestamp: ts, Payload: body,
				IsKeyframe: info.IsKeyframe, IsSeqHeader: info.IsSequenceHeader}, nil
		case tagAudio:
			info, err := flv.InspectAudio(body)
			if err != nil {
				continue
			}
			return &relay.Message{Kind: relay.KindAudio, Timestamp: ts, Payload: body,
				IsSeqHeader: info.IsSequenceHeader}, nil
		case tagScript:
			// Es "onMetaData" + ECMA array: exactamente lo que go-rtmp entrega de un
			// @setDataFrame de OBS, así que va al hub igual.
			return &relay.Message{Kind: relay.KindMeta, Timestamp: ts, Payload: body}, nil
		}
	}
}

// readHeader consume la cabecera de archivo FLV ("FLV", versión, flags, offset) y el
// PreviousTagSize0 que la sigue.
func (d *demuxer) readHeader() error {
	var h [9]byte
	if _, err := io.ReadFull(d.r, h[:]); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return io.EOF
		}
		return err
	}
	if h[0] != 'F' || h[1] != 'L' || h[2] != 'V' {
		return errNotFLV
	}
	offset := binary.BigEndian.Uint32(h[5:9])
	if offset < 9 || offset > 1024 {
		return errNotFLV
	}
	if _, err := d.r.Discard(int(offset-9) + 4); err != nil {
		return io.EOF
	}
	return nil
}
