package mpegts

import (
	"bytes"

	"github.com/asticode/go-astits"

	"github.com/bluenviron/mediacommon/v2/pkg/bits"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mpegts/codecs"
)

// Field pictures can be carried one per PES packet, the second one without PTS (FFmpeg writes this
// when it copies a stream that has both fields of a frame in one PES packet).
// Such a second field is appended to the PES packet of the first one, and the two are returned
// as a single access unit.
//
// Therefore a first field is held until the following video PES packet is received, which delays it
// by one field period. It is delivered without the second one if that PES packet has a PTS,
// and once a second field with PTS has been seen, fields are not held anymore.
// Frame pictures are never held.

const (
	// size of the start of a slice header that contains field_pic_flag and bottom_field_flag.
	sliceHeaderPrefix = 40
	mpeg2FrameStruct  = 3

	// total size of the first fields that can be held by all the tracks of a reader. A held field is
	// the data of a whole PES packet, that can be larger than h264.MaxAccessUnitSize: first fields
	// that do not fit are delivered without waiting.
	maxHeldFieldsSize = 2 * h264.MaxAccessUnitSize
	// SPS above this size are not cached and not used.
	maxCachedSPSSize = 4096
)

type fieldPicture struct {
	bottom bool
	id     uint32 // frame_num (H264) or temporal_reference (MPEG-2)
}

func (f *fieldPicture) completes(first *fieldPicture) bool {
	return f != nil && first != nil && f.bottom != first.bottom && f.id == first.id
}

type videoUnit struct {
	pts      int64
	dts      int64
	streamID uint8
	data     []byte
	field    *fieldPicture
}

type fieldPairer struct {
	mpeg2          bool
	held           *videoUnit
	secondsHavePTS bool
	rawSPS         []byte
	sps            *h264.SPS
}

func newFieldPairer(codec codecs.Codec) *fieldPairer {
	switch codec.(type) {
	case *codecs.H264:
		return &fieldPairer{}

	case *codecs.MPEG1Video:
		return &fieldPairer{mpeg2: true}
	}
	return nil
}

// annexBNext returns the position of the NAL unit (or MPEG-2 start code value) that follows
// the next start code at or after pos, or -1.
func annexBNext(data []byte, pos int) int {
	i := bytes.Index(data[pos:], []byte{0, 0, 1})
	if i < 0 {
		return -1
	}
	return pos + i + 3
}

// field returns the field picture carried by data, if data carries a single field.
func (p *fieldPairer) field(data []byte) *fieldPicture {
	if p.mpeg2 {
		return mpeg2Field(data)
	}
	return p.h264Field(data)
}

func (p *fieldPairer) h264Field(data []byte) *fieldPicture {
	var ret *fieldPicture

	for pos := annexBNext(data, 0); pos >= 0 && pos < len(data); pos = annexBNext(data, pos) {
		switch h264.NALUType(data[pos] & 0x1F) {
		case h264.NALUTypeSPS:
			end := len(data)
			if next := annexBNext(data, pos); next >= 0 {
				end = next - 3
			}
			p.parseSPS(bytes.TrimRight(data[pos:end], "\x00"))

		case h264.NALUTypeNonIDR, h264.NALUTypeIDR:
			f := p.parseSliceHeader(data[pos:min(len(data), pos+sliceHeaderPrefix)])
			if f == nil || (ret != nil && *f != *ret) {
				return nil // frame picture, or both fields are already there
			}
			ret = f
		}
	}

	return ret
}

func (p *fieldPairer) parseSPS(nalu []byte) {
	if len(nalu) > maxCachedSPSSize {
		p.rawSPS = nil
		p.sps = nil
		return
	}

	if bytes.Equal(nalu, p.rawSPS) {
		return
	}
	p.rawSPS = append(p.rawSPS[:0], nalu...)

	var sps h264.SPS
	if sps.Unmarshal(nalu) != nil {
		p.sps = nil
		return
	}
	p.sps = &sps
}

func (p *fieldPairer) parseSliceHeader(nalu []byte) *fieldPicture {
	if p.sps == nil || p.sps.FrameMbsOnlyFlag {
		return nil
	}

	buf := h264.EmulationPreventionRemove(nalu[1:])
	pos := 0

	// first_mb_in_slice, slice_type, pic_parameter_set_id
	for range 3 {
		_, err := bits.ReadGolombUnsigned(buf, &pos)
		if err != nil {
			return nil
		}
	}

	if p.sps.SeparateColourPlaneFlag {
		_, err := bits.ReadBits(buf, &pos, 2)
		if err != nil {
			return nil
		}
	}

	frameNum, err := bits.ReadBits(buf, &pos, int(p.sps.Log2MaxFrameNumMinus4+4))
	if err != nil {
		return nil
	}

	fieldPic, err := bits.ReadFlag(buf, &pos)
	if err != nil || !fieldPic {
		return nil
	}

	bottom, err := bits.ReadFlag(buf, &pos)
	if err != nil {
		return nil
	}

	return &fieldPicture{bottom: bottom, id: uint32(frameNum)}
}

// mpeg2Field reads picture_structure of the picture_coding_extension.
func mpeg2Field(data []byte) *fieldPicture {
	var ret *fieldPicture
	tref := uint32(0)
	pictures := 0

	for pos := annexBNext(data, 0); pos >= 0 && pos < len(data); pos = annexBNext(data, pos) {
		switch {
		case data[pos] == 0x00 && pos+2 < len(data): // picture_start_code
			pictures++
			tref = uint32(data[pos+1])<<2 | uint32(data[pos+2])>>6

		case data[pos] == 0xB5 && pos+3 < len(data) && data[pos+1]>>4 == 8: // picture_coding_extension
			structure := data[pos+3] & 0x03
			if pictures != 1 || structure == 0 || structure == mpeg2FrameStruct {
				return nil
			}
			ret = &fieldPicture{bottom: structure == 2, id: tref}

		case ret == nil && data[pos] >= 0x01 && data[pos] <= 0xAF: // slice of a frame picture or MPEG-1
			return nil
		}
	}

	return ret
}

// trimAUD removes an access unit delimiter from the start of an H264 access unit.
func trimAUD(data []byte) []byte {
	pos := annexBNext(data, 0)
	if pos < 0 || pos >= len(data) || h264.NALUType(data[pos]&0x1F) != h264.NALUTypeAccessUnitDelimiter {
		return data
	}
	next := annexBNext(data, pos)
	if next < 0 {
		return nil
	}
	next -= 3
	if data[next-1] == 0 { // 4-byte start code
		next--
	}
	return data[next:]
}

func (r *Reader) deliver(pid uint16, u *videoUnit) error {
	onData, ok := r.onData[pid]
	if !ok {
		return nil
	}

	r.lastStreamID = u.streamID

	return onData(u.pts, u.dts, u.data)
}

// flushHeld delivers the first fields that are being held.
func (r *Reader) flushHeld() error {
	for _, track := range r.tracks {
		if p := r.pairers[track.PID]; p != nil && p.held != nil {
			u := p.held
			p.held = nil

			err := r.deliver(track.PID, u)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// secondField processes a video PES packet without PTS.
func (r *Reader) secondField(p *fieldPairer, pid uint16, pes *astits.PESData) error {
	field := p.field(pes.Data)
	first := p.held
	p.held = nil

	if first != nil && field.completes(first.field) && !r.dem.lossNear(pid) {
		data := pes.Data
		if !p.mpeg2 {
			data = trimAUD(data)
		}

		if len(first.data)+len(data) <= h264.MaxAccessUnitSize {
			first.data = append(first.data[:len(first.data):len(first.data)], data...)
			return r.deliver(pid, first)
		}
	}

	if field != nil {
		p.secondsHavePTS = false
	}

	r.onDecodeError(errPTSMissing)

	if first != nil {
		return r.deliver(pid, first)
	}
	return nil
}

// heldSize returns the size of the first fields that are being held.
func (r *Reader) heldSize() int {
	n := 0
	for _, p := range r.pairers {
		if p.held != nil {
			n += len(p.held.data)
		}
	}
	return n
}

// videoPES processes a video PES packet with PTS.
func (r *Reader) videoPES(p *fieldPairer, pid uint16, u *videoUnit) error {
	// the SPS is read also when fields are not held anymore, and only up to the first
	// slice of a frame picture.
	u.field = p.field(u.data)

	if first := p.held; first != nil {
		p.held = nil

		// the stream writes a PTS on second fields too
		if u.field.completes(first.field) {
			p.secondsHavePTS = true
		}

		err := r.deliver(pid, first)
		if err != nil {
			return err
		}
	}

	if u.field != nil && !p.secondsHavePTS && r.heldSize()+len(u.data) <= maxHeldFieldsSize {
		p.held = u
		return nil
	}

	return r.deliver(pid, u)
}
