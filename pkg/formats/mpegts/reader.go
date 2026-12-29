package mpegts

import (
	"bytes"
	"errors"
	"fmt"
	"io"

	"github.com/asticode/go-astits"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/ac3"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/eac3"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h265"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg1audio"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mpegts/codecs"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mpegts/substructs"
	"github.com/bluenviron/mediacommon/v2/pkg/rewindablereader"
)

// ReaderOnDecodeErrorFunc is the prototype of the callback passed to OnDecodeError.
type ReaderOnDecodeErrorFunc func(err error)

// ReaderOnDataH264Func is the prototype of the callback passed to OnDataH264.
type ReaderOnDataH264Func func(pts int64, dts int64, au [][]byte) error

// ReaderOnDataH265Func is the prototype of the callback passed to OnDataH265.
type ReaderOnDataH265Func func(pts int64, dts int64, au [][]byte) error

// ReaderOnDataMPEGxVideoFunc is the prototype of the callback passed to OnDataMPEGxVideo.
//
// Deprecated: use ReaderOnDataMPEG4VideoFunc or ReaderOnDataMPEG1VideoFunc instead.
type ReaderOnDataMPEGxVideoFunc func(pts int64, frame []byte) error

// ReaderOnDataMPEG4VideoFunc is the prototype of the callback passed to OnDataMPEG4Video.
type ReaderOnDataMPEG4VideoFunc func(pts int64, frame []byte) error

// ReaderOnDataMPEG1VideoFunc is the prototype of the callback passed to OnDataMPEG1Video.
type ReaderOnDataMPEG1VideoFunc func(pts int64, frame []byte) error

// ReaderOnDataMPEG1VideoDTSFunc is the prototype of the callback passed to OnDataMPEG1Video2.
type ReaderOnDataMPEG1VideoDTSFunc func(pts int64, dts int64, frame []byte) error

// ReaderOnDataOpusFunc is the prototype of the callback passed to OnDataOpus.
type ReaderOnDataOpusFunc func(pts int64, packets [][]byte) error

// ReaderOnDataMPEG4AudioFunc is the prototype of the callback passed to OnDataMPEG4Audio.
type ReaderOnDataMPEG4AudioFunc func(pts int64, aus [][]byte) error

// ReaderOnDataMPEG4AudioLATMFunc is the prototype of the callback passed to OnDataMPEG4AudioLATM.
type ReaderOnDataMPEG4AudioLATMFunc func(pts int64, els [][]byte) error

// ReaderOnDataMPEG1AudioFunc is the prototype of the callback passed to OnDataMPEG1Audio.
type ReaderOnDataMPEG1AudioFunc func(pts int64, frames [][]byte) error

// ReaderOnDataAC3Func is the prototype of the callback passed to OnDataAC3.
type ReaderOnDataAC3Func func(pts int64, frame []byte) error

// ReaderOnDataEAC3Func is the prototype of the callback passed to OnDataEAC3.
type ReaderOnDataEAC3Func func(pts int64, frame []byte) error

// ReaderOnDataKLVFunc is the prototype of the callback passed to OnDataKLV.
type ReaderOnDataKLVFunc func(pts int64, data []byte) error

// ReaderOnDataDVBSubtitleFunc is the prototype of the callback passed to OnDataDVBSubtitle.
type ReaderOnDataDVBSubtitleFunc func(pts int64, data []byte) error

// ReaderOnDataOpaqueFunc is the prototype of the callback passed to OnDataOpaque.
type ReaderOnDataOpaqueFunc func(pts int64, streamID uint8, data []byte) error

// An audio access unit, frame or packet is split into a value of tens of bytes, therefore a PES packet
// filled with very small ones needs much more memory than its size. Only video PES packets can be larger
// than the maximum value of PES_packet_length.
const maxAudioPESDataSize = 0xFFFF

func checkAudioPESData(data []byte) error {
	if len(data) > maxAudioPESDataSize {
		return fmt.Errorf("audio PES data size (%d) is too big, maximum is %d", len(data), maxAudioPESDataSize)
	}
	return nil
}

func findPMT(dem *robustDemuxer) (*astits.PMTData, error) {
	pmt, _, err := findPMTWithPID(dem)
	return pmt, err
}

func findPMTWithPID(dem *robustDemuxer) (*astits.PMTData, uint16, error) {
	for {
		data, err := dem.nextData()
		if err != nil {
			return nil, 0, err
		}

		if data.PMT != nil {
			return data.PMT, data.PID, nil
		}
	}
}

// opaqueStreamTypes are the stream types, otherwise unsupported, that are exposed as codecs.Opaque.
// The value tells whether the stream carries sections (true) or PES packets (false).
var opaqueStreamTypes = map[uint8]bool{
	// timed metadata carried in PES packets, i.e. timed ID3.
	// Streams that carry KLV are exposed as codecs.KLV.
	uint8(astits.StreamTypeMetadata): false,

	// SCTE-35 splice information sections.
	0x86: true,
}

func readMetadataAUWrapper(in []byte) ([]byte, error) {
	expectedSeqNum := 0

	var au substructs.MetadataAUCell
	n, err := au.Unmarshal(in)
	if err != nil {
		return nil, err
	}

	if int(au.SequenceNumber) != expectedSeqNum {
		return nil, fmt.Errorf("unexpected sequence number: %d, expected %d", au.SequenceNumber, expectedSeqNum)
	}
	expectedSeqNum++

	switch au.CellFragmentIndication {
	case 0b11:
		if n != len(in) {
			return nil, fmt.Errorf("unread bytes detected")
		}
		return au.AUCellData, nil

	case 0b10:

	default:
		return nil, fmt.Errorf("unexpected cell_fragment_indication %v", au.CellFragmentIndication)
	}

	out := au.AUCellData

	for {
		var n2 int
		n2, err = au.Unmarshal(in[n:])
		if err != nil {
			return nil, err
		}
		n += n2

		if int(au.SequenceNumber) != expectedSeqNum {
			return nil, fmt.Errorf("unexpected sequence number: %d, expected %d", au.SequenceNumber, expectedSeqNum)
		}
		expectedSeqNum++

		out = append(out, au.AUCellData...)

		switch au.CellFragmentIndication {
		case 0b01:
			if n != len(in) {
				return nil, fmt.Errorf("unread bytes detected")
			}
			return out, nil

		case 0b00:

		default:
			return nil, fmt.Errorf("unexpected cell_fragment_indication %v", au.CellFragmentIndication)
		}
	}
}

func writeMetadataAUWrapper(in []byte) ([]byte, error) {
	const maxDataPerCell = 65535
	dataLen := len(in)
	cellCount := dataLen / maxDataPerCell
	if (dataLen % maxDataPerCell) != 0 {
		cellCount++
	}

	bufLen := 5*cellCount + dataLen
	out := make([]byte, bufLen)
	n := 0

	for i := range cellCount {
		cellDataLen := min(maxDataPerCell, len(in))
		cellData := in[:cellDataLen]
		in = in[cellDataLen:]

		var fragmentIndication uint8
		switch {
		case cellCount == 1:
			fragmentIndication = 0b11

		case i == 0:
			fragmentIndication = 0b10

		case i == cellCount-1:
			fragmentIndication = 0b01

		default:
			fragmentIndication = 0b00
		}

		n2, err := substructs.MetadataAUCell{
			MetadataServiceID:      0,
			SequenceNumber:         uint8(i),
			CellFragmentIndication: fragmentIndication,
			DecoderConfigFlag:      false,
			RandomAccessIndicator:  true,
			AUCellData:             cellData,
		}.MarshalTo(out[n:])
		if err != nil {
			return nil, err
		}
		n += n2
	}

	return out, nil
}

// Reader is a MPEG-TS reader.
type Reader struct {
	R io.Reader

	tracks        []*Track
	programDescs  []byte
	lastStreamID  uint8
	tracksByPID   map[uint16]*Track
	preDem        *preDemuxer
	dem           *robustDemuxer
	onDecodeError ReaderOnDecodeErrorFunc
	onData        map[uint16]func(int64, int64, []byte) error
	pairers       map[uint16]*fieldPairer
	programSig    []byte
}

var errPTSMissing = errors.New("PTS is missing")

// Initialize initializes a Reader.
func (r *Reader) Initialize() error {
	rr := &rewindablereader.Reader{R: r.R}

	preDem := &preDemuxer{R: rr}
	preDem.initialize()
	dem := &robustDemuxer{R: preDem}
	dem.initialize()
	dem.enablePSICapture()

	pmt, pmtPID, err := findPMTWithPID(dem)
	if err != nil {
		return err
	}

	// raw PMT, needed to read descriptors verbatim.
	// If it's not available, opaque streams are not detected.
	var rawPMT rawPMT
	hasRawPMT := false
	if raw, ok := dem.ptsInterceptor.rawPMTs[pmtPID]; ok {
		hasRawPMT = rawPMT.unmarshal(raw) == nil
	}

	tracks := make([]*Track, len(pmt.ElementaryStreams))

	for i, es := range pmt.ElementaryStreams {
		var track Track
		err = track.unmarshal(dem, es)
		if err != nil {
			return err
		}

		if _, ok := track.Codec.(*codecs.Unsupported); ok && hasRawPMT {
			if opaque := findOpaqueCodec(&rawPMT, es); opaque != nil {
				track.Codec = opaque
			}
		}

		tracks[i] = &track
	}

	r.tracks = tracks
	if hasRawPMT {
		r.programDescs = rawPMT.ProgramInfo
	}

	r.tracksByPID = make(map[uint16]*Track)
	for _, track := range tracks {
		r.tracksByPID[track.PID] = track
	}

	// rewind demuxer
	rr.Rewind()
	r.preDem = &preDemuxer{R: rr}
	r.preDem.initialize()
	r.dem = &robustDemuxer{R: r.preDem}
	r.dem.initialize()

	var sectionPIDs []uint16
	for _, track := range tracks {
		// packets of a track can precede the PMT
		r.dem.ptsInterceptor.declareStream(track.PID)

		if opaque, ok := track.Codec.(*codecs.Opaque); ok && opaque.Sections {
			sectionPIDs = append(sectionPIDs, track.PID)
		}
	}
	if len(sectionPIDs) != 0 {
		r.dem.captureSections(sectionPIDs)
	}

	r.onDecodeError = func(_ error) {}
	r.onData = make(map[uint16]func(int64, int64, []byte) error)

	r.pairers = make(map[uint16]*fieldPairer)
	for _, track := range tracks {
		if p := newFieldPairer(track.Codec); p != nil {
			r.pairers[track.PID] = p
			r.dem.watchContinuity(track.PID)
		}
	}

	return nil
}

// NewReader allocates a Reader.
//
// Deprecated: replaced by Reader.Initialize.
func NewReader(br io.Reader) (*Reader, error) {
	r := &Reader{
		R: br,
	}
	err := r.Initialize()
	return r, err
}

func findOpaqueCodec(pmt *rawPMT, es *astits.PMTElementaryStream) *codecs.Opaque {
	sections, ok := opaqueStreamTypes[uint8(es.StreamType)]
	if !ok {
		return nil
	}

	for _, rs := range pmt.Streams {
		if rs.PID == es.ElementaryPID && rs.StreamType == uint8(es.StreamType) {
			return &codecs.Opaque{
				StreamType:  rs.StreamType,
				Descriptors: rs.Descriptors,
				Sections:    sections,
			}
		}
	}
	return nil
}

// ProgramDescriptors returns the raw descriptor loop of the program (program_info of the PMT).
// It is empty when the program has no descriptors, or when the PMT could not be read verbatim.
func (r *Reader) ProgramDescriptors() []byte {
	return r.programDescs
}

// Tracks returns detected tracks.
func (r *Reader) Tracks() []*Track {
	return r.tracks
}

// OnDecodeError sets a callback that is called when a non-fatal decode error occurs.
func (r *Reader) OnDecodeError(cb ReaderOnDecodeErrorFunc) {
	r.onDecodeError = cb
	r.preDem.OnDecodeError = cb
	r.dem.OnDecodeError = cb
}

// OnDataH265 sets a callback that is called when data from an H265 track is received.
func (r *Reader) OnDataH265(track *Track, cb ReaderOnDataH265Func) {
	r.onData[track.PID] = func(pts int64, dts int64, data []byte) error {
		var au h264.AnnexB
		err := au.Unmarshal(data)
		if err != nil {
			r.onDecodeError(err)
			return nil
		}

		if au[0][0] == byte(h265.NALUType_AUD_NUT<<1) {
			au = au[1:]

			if len(au) == 0 {
				r.onDecodeError(fmt.Errorf("empty access unit"))
				return nil
			}
		}

		return cb(pts, dts, au)
	}
}

// OnDataH264 sets a callback that is called when data from an H264 track is received.
func (r *Reader) OnDataH264(track *Track, cb ReaderOnDataH264Func) {
	r.onData[track.PID] = func(pts int64, dts int64, data []byte) error {
		var au h264.AnnexB
		err := au.Unmarshal(data)
		if err != nil {
			r.onDecodeError(err)
			return nil
		}

		if au[0][0] == byte(h264.NALUTypeAccessUnitDelimiter) {
			au = au[1:]

			if len(au) == 0 {
				r.onDecodeError(fmt.Errorf("empty access unit"))
				return nil
			}
		}

		return cb(pts, dts, au)
	}
}

// OnDataMPEGxVideo sets a callback that is called when data from an MPEG-1/2/4 Video track is received.
//
// Deprecated: use OnDataMPEG4Video or OnDataMPEG1Video instead.
func (r *Reader) OnDataMPEGxVideo(track *Track, cb ReaderOnDataMPEGxVideoFunc) {
	r.onData[track.PID] = func(pts int64, _ int64, data []byte) error {
		if len(data) == 0 {
			r.onDecodeError(fmt.Errorf("empty frame"))
			return nil
		}

		return cb(pts, data)
	}
}

// OnDataMPEG4Video sets a callback that is called when data from an MPEG-4 Video track is received.
func (r *Reader) OnDataMPEG4Video(track *Track, cb ReaderOnDataMPEG4VideoFunc) {
	r.onData[track.PID] = func(pts int64, _ int64, data []byte) error {
		if len(data) == 0 {
			r.onDecodeError(fmt.Errorf("empty frame"))
			return nil
		}

		return cb(pts, data)
	}
}

// OnDataMPEG1Video sets a callback that is called when data from an MPEG-1/2 Video track is received.
func (r *Reader) OnDataMPEG1Video(track *Track, cb ReaderOnDataMPEG1VideoFunc) {
	r.onData[track.PID] = func(pts int64, _ int64, data []byte) error {
		err := validateMPEG1VideoFrame(data)
		if err != nil {
			r.onDecodeError(err)
			return nil
		}

		return cb(pts, data)
	}
}

// OnDataMPEG1Video2 is like OnDataMPEG1Video but also returns the DTS of the PES packet
// (equal to the PTS when the packet has no DTS).
func (r *Reader) OnDataMPEG1Video2(track *Track, cb ReaderOnDataMPEG1VideoDTSFunc) {
	r.onData[track.PID] = func(pts int64, dts int64, data []byte) error {
		err := validateMPEG1VideoFrame(data)
		if err != nil {
			r.onDecodeError(err)
			return nil
		}

		return cb(pts, dts, data)
	}
}

// OnDataOpus sets a callback that is called when data from an Opus track is received.
func (r *Reader) OnDataOpus(track *Track, cb ReaderOnDataOpusFunc) {
	r.onData[track.PID] = func(pts int64, dts int64, data []byte) error {
		if pts != dts {
			r.onDecodeError(fmt.Errorf("PTS is not equal to DTS"))
			return nil
		}

		if err := checkAudioPESData(data); err != nil {
			r.onDecodeError(err)
			return nil
		}

		pos := 0
		var packets [][]byte

		for {
			var au substructs.OpusAccessUnit
			n, err := au.Unmarshal(data[pos:])
			if err != nil {
				r.onDecodeError(err)
				return nil
			}
			pos += n

			packets = append(packets, au.Packet)

			if len(data[pos:]) == 0 {
				break
			}
		}

		return cb(pts, packets)
	}
}

// OnDataMPEG4Audio sets a callback that is called when data from an MPEG-4 Audio track is received.
func (r *Reader) OnDataMPEG4Audio(track *Track, cb ReaderOnDataMPEG4AudioFunc) {
	r.onData[track.PID] = func(pts int64, dts int64, data []byte) error {
		if pts != dts {
			r.onDecodeError(fmt.Errorf("PTS is not equal to DTS"))
			return nil
		}

		if err := checkAudioPESData(data); err != nil {
			r.onDecodeError(err)
			return nil
		}

		var pkts mpeg4audio.ADTSPackets
		err := pkts.Unmarshal(data)
		if err != nil {
			r.onDecodeError(fmt.Errorf("invalid ADTS: %w", err))
			return nil
		}

		aus := make([][]byte, len(pkts))
		for i, pkt := range pkts {
			aus[i] = pkt.AU
		}

		return cb(pts, aus)
	}
}

// OnDataMPEG4AudioLATM sets a callback that is called when data from an MPEG-4 Audio LATM track is received.
func (r *Reader) OnDataMPEG4AudioLATM(track *Track, cb ReaderOnDataMPEG4AudioLATMFunc) {
	r.onData[track.PID] = func(pts int64, dts int64, data []byte) error {
		if pts != dts {
			r.onDecodeError(fmt.Errorf("PTS is not equal to DTS"))
			return nil
		}

		if err := checkAudioPESData(data); err != nil {
			r.onDecodeError(err)
			return nil
		}

		var s mpeg4audio.AudioSyncStream
		err := s.Unmarshal(data)
		if err != nil {
			r.onDecodeError(err)
			return nil
		}

		return cb(pts, s.AudioMuxElements)
	}
}

// OnDataMPEG1Audio sets a callback that is called when data from an MPEG-1 Audio track is received.
func (r *Reader) OnDataMPEG1Audio(track *Track, cb ReaderOnDataMPEG1AudioFunc) {
	r.onData[track.PID] = func(pts int64, dts int64, data []byte) error {
		if pts != dts {
			r.onDecodeError(fmt.Errorf("PTS is not equal to DTS"))
			return nil
		}

		var frames [][]byte

		for {
			var h mpeg1audio.FrameHeader
			err := h.Unmarshal(data)
			if err != nil {
				r.onDecodeError(err)
				return nil
			}

			fl := h.FrameLen()
			if len(data) < fl {
				r.onDecodeError(fmt.Errorf("buffer is too short"))
				return nil
			}

			var frame []byte
			frame, data = data[:fl], data[fl:]

			frames = append(frames, frame)

			if len(data) == 0 {
				break
			}
		}

		return cb(pts, frames)
	}
}

// OnDataAC3 sets a callback that is called when data from an AC-3 track is received.
func (r *Reader) OnDataAC3(track *Track, cb ReaderOnDataAC3Func) {
	r.onData[track.PID] = func(pts int64, dts int64, data []byte) error {
		if pts != dts {
			r.onDecodeError(fmt.Errorf("PTS is not equal to DTS"))
			return nil
		}

		var syncInfo ac3.SyncInfo
		err := syncInfo.Unmarshal(data)
		if err != nil {
			r.onDecodeError(err)
			return nil
		}
		size := syncInfo.FrameSize()

		if size != len(data) {
			r.onDecodeError(fmt.Errorf("unexpected frame size: got %d, expected %d", len(data), size))
			return nil
		}

		return cb(pts, data)
	}
}

// OnDataEAC3 sets a callback that is called when data from an E-AC-3 track is received.
// E-AC3 supports multiple substreams (independent + dependent) concatenated together.
// We validate only the first substream's sync header and pass the full data to the callback.
func (r *Reader) OnDataEAC3(track *Track, cb ReaderOnDataEAC3Func) {
	r.onData[track.PID] = func(pts int64, dts int64, data []byte) error {
		if pts != dts {
			r.onDecodeError(fmt.Errorf("PTS is not equal to DTS"))
			return nil
		}

		// Validate E-AC3 sync header
		var syncInfo eac3.SyncInfo
		err := syncInfo.Unmarshal(data)
		if err != nil {
			r.onDecodeError(err)
			return nil
		}

		// E-AC3 allows multiple substreams concatenated together (independent + dependent).
		// The frmsiz in the header only covers the first substream.
		// Rather than parsing all substreams, we just validate the sync header and
		// pass the full data. The downstream decoder will handle substream parsing.
		// This matches how other decoders (FFmpeg) handle E-AC3 PES packets.

		return cb(pts, data)
	}
}

// OnDataKLV sets a callback that is called when data from a KLV track is received.
func (r *Reader) OnDataKLV(track *Track, cb ReaderOnDataKLVFunc) {
	codec := track.Codec.(*codecs.KLV)

	if codec.Synchronous {
		r.onData[track.PID] = func(pts int64, _ int64, data []byte) error {
			out, err := readMetadataAUWrapper(data)
			if err != nil {
				r.onDecodeError(err)
				return nil
			}

			return cb(pts, out)
		}
	} else {
		r.onData[track.PID] = func(pts int64, _ int64, data []byte) error {
			if len(data) == 0 {
				r.onDecodeError(fmt.Errorf("empty KLV payload"))
				return nil
			}

			return cb(pts, data)
		}
	}
}

// OnDataOpaque sets a callback that is called when data from an Opaque track is received.
// For tracks that carry PES packets, data is the PES payload, pts is the PES PTS
// and streamID is the stream_id of the PES.
// For tracks that carry sections streamID is zero.
// For tracks that carry sections, data is a complete section, including the CRC,
// and pts is the PTS of the last PES that has been received before the section
// (sections that are received before any PES are dropped).
func (r *Reader) OnDataOpaque(track *Track, cb ReaderOnDataOpaqueFunc) {
	r.onData[track.PID] = func(pts int64, _ int64, data []byte) error {
		if len(data) == 0 {
			r.onDecodeError(fmt.Errorf("empty opaque payload"))
			return nil
		}

		return cb(pts, r.lastStreamID, data)
	}
}

// OnDataDVBSubtitle sets a callback that is called when data from a DVB subtitle track is received.
func (r *Reader) OnDataDVBSubtitle(track *Track, cb ReaderOnDataDVBSubtitleFunc) {
	r.onData[track.PID] = func(pts int64, _ int64, data []byte) error {
		if len(data) == 0 {
			r.onDecodeError(fmt.Errorf("empty payload"))
			return nil
		}

		return cb(pts, data)
	}
}

// Read reads data.
func (r *Reader) Read() error {
	data, err := r.dem.nextData()
	if err != nil {
		if err2 := r.flushHeld(); err2 != nil {
			return err2
		}
		return err
	}

	// held fields do not survive a change of the program
	if data.PMT != nil && r.programChanged(data.PMT) {
		err = r.flushHeld()
		for pid, p := range r.pairers {
			r.pairers[pid] = &fieldPairer{mpeg2: p.mpeg2}
		}
		return err
	}

	if data.Section != nil {
		if data.lastPTS == nil {
			r.onDecodeError(fmt.Errorf("section received before any PTS"))
			return nil
		}

		onData, ok := r.onData[data.PID]
		if !ok {
			return nil
		}

		r.lastStreamID = 0
		return onData(*data.lastPTS, *data.lastPTS, data.Section)
	}

	if data.PES == nil {
		return nil
	}

	track, ok := r.tracksByPID[data.PID]
	if !ok {
		r.onDecodeError(fmt.Errorf("received data from undeclared track with PID %d", data.PID))
		return nil
	}

	var pts int64
	var dts int64

	if klvCodec, ok2 := track.Codec.(*codecs.KLV); ok2 && !klvCodec.Synchronous {
		if data.lastPTS == nil {
			return nil
		}

		pts = *data.lastPTS
	} else {
		if data.PES.Header.OptionalHeader == nil ||
			data.PES.Header.OptionalHeader.PTSDTSIndicator == astits.PTSDTSIndicatorNoPTSOrDTS ||
			data.PES.Header.OptionalHeader.PTSDTSIndicator == astits.PTSDTSIndicatorIsForbidden {
			if pairer := r.pairers[data.PID]; pairer != nil {
				return r.secondField(pairer, data.PID, data.PES)
			}

			r.onDecodeError(errPTSMissing)
			return nil
		}

		pts = data.PES.Header.OptionalHeader.PTS.Base

		if data.PES.Header.OptionalHeader.PTSDTSIndicator == astits.PTSDTSIndicatorBothPresent {
			dts = data.PES.Header.OptionalHeader.DTS.Base
		} else {
			dts = pts
		}
	}

	u := &videoUnit{pts: pts, dts: dts, streamID: data.PES.Header.StreamID, data: data.PES.Data}

	if pairer := r.pairers[data.PID]; pairer != nil {
		return r.videoPES(pairer, data.PID, u)
	}

	return r.deliver(data.PID, u)
}

func (r *Reader) programChanged(pmt *astits.PMTData) bool {
	var sig []byte
	for _, es := range pmt.ElementaryStreams {
		sig = append(sig, byte(es.ElementaryPID>>8), byte(es.ElementaryPID), byte(es.StreamType))
	}

	changed := r.programSig != nil && !bytes.Equal(sig, r.programSig)
	r.programSig = sig

	return changed
}

// validateMPEG1VideoFrame checks that the frame and every unit of it that begins with a start code
// have at least 4 bytes, which is needed to read the unit type (RFC 2250 packetizers rely on it).
func validateMPEG1VideoFrame(frame []byte) error {
	if len(frame) == 0 {
		return fmt.Errorf("empty frame")
	}

	for {
		if len(frame) < 4 {
			return fmt.Errorf("frame is too short")
		}

		end := bytes.Index(frame[4:], []byte{0, 0, 1})
		if end < 0 {
			return nil
		}
		frame = frame[4+end:]
	}
}
