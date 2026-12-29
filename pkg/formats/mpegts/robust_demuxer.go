package mpegts

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/asticode/go-astits"
)

// this is a wrapper around astits.Demuxer with the following differences:
// - non-fatal errors are not returned, but routed to OnDecodeError.
// - last PTS is intercepted and returned.

const (
	packetSize = 188
	syncByte   = 0x47
	pidNull    = 0x1FFF
)

// astits holds the packets of each PID until the unit that they carry is complete, without any limit.
// The limits are applied to the size of the held packets (188 bytes each, whatever their payload).
//
// The largest unit that can be used is a PES packet with an access unit of h264.MaxAccessUnitSize or
// h265.MaxAccessUnitSize (8 MiB), and the per-PID limit is twice that. The total limit leaves room for
// the other PIDs of the program, that are interleaved with it.
const (
	maxPendingPIDBytes = 16 * 1024 * 1024
	maxPendingBytes    = 32 * 1024 * 1024
)

// Units of the PIDs that astits parses as tables are limited separately, since the parsed form of a
// table is much larger than the table itself (a descriptor of 2 bytes becomes a struct of hundreds of
// bytes). A section is at most 4096 bytes, and a section can start only in the first packet of a unit,
// therefore a valid unit is shorter than 5 KiB. The limit allows about 16 sections of the maximum size.
// The packets of a unit beyond the limit are dropped.
const maxPSIUnitBytes = 64 * 1024

// astits keeps the packets of a PID in a slice. When packets have been lost, it empties the slice
// without releasing its backing array, therefore the packets stay in memory until they are overwritten
// or until the next payload unit start, that allocates a new array. The new array has the capacity of
// the previous one, and each PID has its own.
const (
	// memory of a slot of the backing array, including the excess capacity left by append().
	pendingSlotBytes = 2 * 8
)

// pendingUnit mirrors the packets that astits holds for a PID.
type pendingUnit struct {
	size     int // size of the queued packets
	retained int // size of the packets referenced by the backing array, queued or not
	peak     int // maximum size of the queued packets, that sets the capacity of the array
	cc       byte
	dropping bool // packets of the unit are being dropped, since it exceeds the limit of a table
}

func (u pendingUnit) memory() int {
	return u.retained + u.peak/packetSize*pendingSlotBytes
}

// https://github.com/asticode/go-astits/blob/f593538dc04ea116394690b6cf3c916e16f0195f/data.go#L120
func isPESPayload(i []byte) bool {
	return uint32(i[0])<<16|uint32(i[1])<<8|uint32(i[2]) == 1
}

// https://github.com/asticode/go-astits/blob/f593538dc04ea116394690b6cf3c916e16f0195f/data_pes.go#L150
func hasPESOptionalHeader(streamID uint8) bool {
	return streamID != astits.StreamIDPaddingStream && streamID != astits.StreamIDPrivateStream2
}

func parseClock(b []byte) int64 {
	return int64((((uint64(b[0]) >> 1) & 0x7) << 30) | (uint64(b[1]) << 22) |
		(((uint64(b[2]) >> 1) & 0x7f) << 15) | (uint64(b[3]) << 7) | ((uint64(b[4]) >> 1) & 0x7f))
}

type wrappedError struct {
	w error
}

func (w wrappedError) Error() string {
	return w.w.Error()
}

type errorWrapper struct {
	R io.Reader
}

func (r *errorWrapper) Read(p []byte) (int, error) {
	n, err := r.R.Read(p)
	if err != nil {
		// keep io.EOF and io.ErrUnexpectedEOF untouched
		// since they are needed by astits to handle the last packet of a stream.
		// they are transformed into astits.ErrNoMorePackets.
		// https://github.com/asticode/go-astits/blob/7c2bf6b71173d24632371faa01f28a9122db6382/packet_buffer.go#L131
		if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			err = &wrappedError{w: err}
		}
	}
	return n, err
}

// capturedSection is a section received on a PID that has been registered with captureSections.
type capturedSection struct {
	pid     uint16
	lastPTS *int64
	data    []byte
}

type ptsInterceptor struct {
	R io.Reader

	hasLastPTS bool
	lastPTS    int64

	// raw PSI capture, used to read PMT descriptors verbatim.
	capturePSI bool
	patAsm     sectionAssembler
	pmtAsms    map[uint16]*sectionAssembler
	rawPMTs    map[uint16][]byte

	// private section capture, used for streams that carry sections.
	sectionAsms map[uint16]*sectionAssembler
	sections    []capturedSection

	// sections are drained by robustDemuxer.nextData once a full PAT/PMT/PES completes, so a
	// publisher that only sends sections could grow them without bound: they are capped.
	sectionBytes    int
	droppedSections uint64

	// packets held by astits, by PID, and the error to return once a limit is exceeded.
	pending     map[uint16]pendingUnit
	pendingSize int
	pendingErr  error

	// PIDs that astits parses as tables because a PAT declares them as PMT PIDs, elementary PIDs
	// declared by the PMTs that have been received, and PIDs of the tracks of the reader.
	pmtPIDs   map[uint16]bool
	esPIDs    map[uint16]bool
	trackPIDs map[uint16]bool

	// continuity of the PIDs that have been registered with watchContinuity.
	continuity map[uint16]*continuityState
}

// continuityState tells whether packets have been lost around the last two PES packets of a PID.
type continuityState struct {
	started bool
	cc      byte
	lost    bool    // since the last payload unit start
	history [2]bool // at the last two payload unit starts
}

func (s *continuityState) push(p []byte) {
	hasPayload := p[3]&0x10 != 0
	discontinuity := p[3]&0x20 != 0 && p[4] > 0 && p[5]&0x80 != 0
	cc := p[3] & 0x0F

	if discontinuity || p[1]&0x80 != 0 { // transport_error_indicator
		s.lost = true
	}

	if !hasPayload {
		return
	}

	if s.started && cc != s.cc && cc != (s.cc+1)&0x0F {
		s.lost = true
	}
	s.started = true
	s.cc = cc

	if p[1]&0x40 != 0 {
		s.history = [2]bool{s.history[1], s.lost}
		s.lost = false
	}
}

const (
	// maximum number of captured sections that wait to be drained.
	maxPendingSections = 64
	// maximum total size of captured sections that wait to be drained.
	maxPendingSectionBytes = 64 * 1024
	// a section that cannot hold the 3-byte header and the CRC32 is invalid.
	minSectionSize = 3 + 4
)

func (r *ptsInterceptor) capturePacket(p []byte) {
	pid := uint16(p[1]&0x1F)<<8 | uint16(p[2])

	if r.capturePSI {
		if pid == pidPAT {
			for _, sec := range r.patAsm.push(p) {
				pmtPIDs, err := parsePAT(sec)
				if err != nil {
					continue
				}
				for _, pmtPID := range pmtPIDs {
					if _, ok := r.pmtAsms[pmtPID]; !ok {
						r.pmtAsms[pmtPID] = &sectionAssembler{}
					}
				}
			}
		} else if asm, ok := r.pmtAsms[pid]; ok {
			for _, sec := range asm.push(p) {
				if len(sec) > 0 && sec[0] == tableIDPMT && crc32MPEG(sec) == 0 {
					r.rawPMTs[pid] = sec
				}
			}
		}
	}

	if st, ok := r.continuity[pid]; ok {
		st.push(p)
	}

	if asm, ok := r.sectionAsms[pid]; ok {
		for _, sec := range asm.push(p) {
			if len(sec) < minSectionSize ||
				len(r.sections) >= maxPendingSections ||
				r.sectionBytes+len(sec) > maxPendingSectionBytes {
				r.droppedSections++
				continue
			}
			r.sectionBytes += len(sec)
			cs := capturedSection{pid: pid, data: sec}
			if r.hasLastPTS {
				pts := r.lastPTS
				cs.lastPTS = &pts
			}
			r.sections = append(r.sections, cs)
		}
	}
}

// skip tells whether a packet must not be given to astits. It concerns the PIDs that astits parses as
// tables: the PAT, the PMT PIDs, and the DVB table PIDs that no PMT declares as elementary streams.
//
// The reader does not read DVB tables, therefore their packets are dropped, unless the PID is the one
// of a track: in this case packets can precede the PMT.
//
// The packets that would make a table unit exceed its limit are dropped too. An error is returned for
// the first one of each unit. This does not close the stream, since a PID that was a PMT PID stays one
// for astits, even if it carries something else afterwards.
func (r *ptsInterceptor) skip(p *astits.Packet) (bool, error) {
	pid := p.Header.PID
	table := pid == pidPAT || r.pmtPIDs[pid]

	// https://github.com/asticode/go-astits/blob/f593538dc04ea116394690b6cf3c916e16f0195f/data.go#L117
	dvb := (pid >= 0x10 && pid <= 0x14) || (pid >= 0x1e && pid <= 0x1f)
	if dvb && !table && !r.esPIDs[pid] {
		if !r.trackPIDs[pid] {
			return true, nil
		}
		table = true
	}

	if !table || p.Header.PayloadUnitStartIndicator {
		return false, nil
	}

	u := r.pending[pid]
	if u.size+packetSize <= maxPSIUnitBytes {
		return false, nil
	}

	if u.dropping {
		return true, nil
	}

	u.dropping = true
	r.pending[pid] = u

	return true, fmt.Errorf("table data of PID %d exceeds %d bytes, dropping it", pid, maxPSIUnitBytes)
}

func (r *ptsInterceptor) declareTrack(pid uint16) {
	if r.trackPIDs == nil {
		r.trackPIDs = make(map[uint16]bool)
	}
	r.trackPIDs[pid] = true
}

// declare records the PIDs that are declared by a PAT or by a PMT, like astits does.
// It returns the PIDs that have been declared as PMT PIDs while astits holds too much data for them.
func (r *ptsInterceptor) declare(data *astits.DemuxerData) []uint16 {
	var oversized []uint16

	if data.PAT != nil {
		for _, program := range data.PAT.Programs {
			// program number 0 is the network PID
			if program.ProgramNumber == 0 {
				continue
			}

			if r.pmtPIDs == nil {
				r.pmtPIDs = make(map[uint16]bool)
			}
			r.pmtPIDs[program.ProgramMapID] = true

			// packets received before the PAT are parsed as a table too.
			if r.pending[program.ProgramMapID].size > maxPSIUnitBytes {
				oversized = append(oversized, program.ProgramMapID)
			}
		}
	}

	if data.PMT != nil {
		for _, es := range data.PMT.ElementaryStreams {
			if r.esPIDs == nil {
				r.esPIDs = make(map[uint16]bool)
			}
			r.esPIDs[es.ElementaryPID] = true
		}
	}

	return oversized
}

// reset forgets what mirrors the content of astits, when a new astits demuxer is created.
func (r *ptsInterceptor) reset() {
	r.pmtPIDs = nil
	r.esPIDs = nil
	r.pending = nil
	r.pendingSize = 0
}

// hold accounts for a packet that astits is going to store. It is called from the packet skipper of
// astits, that receives the packets whose header and adaptation field have been parsed, and therefore
// not the ones that astits discards with an error. It follows the rules that astits uses to add
// packets to a PID and to discard the ones that are already there.
func (r *ptsInterceptor) hold(p *astits.Packet) error {
	// packets with a transport error or without payload are not stored.
	if p.Header.TransportErrorIndicator || !p.Header.HasPayload {
		return nil
	}

	pid := p.Header.PID
	cc := p.Header.ContinuityCounter
	discontinuity := p.Header.HasAdaptationField && p.AdaptationField.DiscontinuityIndicator
	u := r.pending[pid]
	prevMemory := u.memory()

	if u.size != 0 {
		switch {
		case !discontinuity && cc != (u.cc+1)&0x0F:
			u.size = 0

		case cc == u.cc: // duplicate
			return nil
		}
	}

	if p.Header.PayloadUnitStartIndicator {
		u.size = 0
		u.retained = 0
		u.dropping = false
	}

	u.size += packetSize
	// new packets overwrite the retained ones, they are not added to them.
	u.retained = max(u.retained, u.size)
	u.peak = max(u.peak, u.size)
	u.cc = cc
	r.pendingSize += u.memory() - prevMemory

	if r.pending == nil {
		r.pending = make(map[uint16]pendingUnit)
	}
	r.pending[pid] = u

	if u.retained > maxPendingPIDBytes {
		return fmt.Errorf("unfinished data of PID %d exceeds %d bytes", pid, maxPendingPIDBytes)
	}

	if r.pendingSize > maxPendingBytes {
		return fmt.Errorf("unfinished data of all PIDs exceeds %d bytes", maxPendingBytes)
	}

	return nil
}

func (r *ptsInterceptor) Read(p []byte) (int, error) {
	if len(p) != packetSize {
		return 0, fmt.Errorf("unsupported")
	}

	if r.pendingErr != nil {
		return 0, &wrappedError{w: r.pendingErr}
	}

	for {
		_, err := io.ReadFull(r.R, p)
		if err != nil {
			return 0, err
		}

		// null packets carry nothing, and astits would store the ones whose continuity counter changes.
		if p[0] != syncByte || uint16(p[1]&0x1F)<<8|uint16(p[2]) != pidNull {
			break
		}
	}

	if p[0] == syncByte {
		if r.capturePSI || len(r.sectionAsms) != 0 || len(r.continuity) != 0 {
			r.capturePacket(p)
		}

		hasPayload := (p[3]&0x10 > 0)
		payloadStartIndicator := (p[1]&0x40 > 0)

		if payloadStartIndicator && hasPayload {
			payloadPos := 4
			hasAdaptationField := (p[3]&0x20 > 0)

			if hasAdaptationField {
				adaptationFieldLength := int(p[4])
				payloadPos += 1 + adaptationFieldLength
			}

			if payloadPos <= (packetSize - 14) {
				payload := p[payloadPos:]

				if isPESPayload(payload) {
					streamID := payload[3]

					if hasPESOptionalHeader(streamID) {
						ptsDTSIndicator := (payload[7] >> 6) & 0x03

						if ptsDTSIndicator == astits.PTSDTSIndicatorOnlyPTS ||
							ptsDTSIndicator == astits.PTSDTSIndicatorBothPresent {
							r.hasLastPTS = true
							r.lastPTS = parseClock(payload[9:14])
						}
					}
				}
			}
		}
	}

	return packetSize, nil
}

type robustDemuxerData struct {
	lastPTS *int64
	PID     uint16
	PMT     *astits.PMTData
	PES     *astits.PESData
	Section []byte // complete private section, only for PIDs registered with captureSections
}

type robustDemuxer struct {
	R             io.Reader
	OnDecodeError func(err error)

	dem            *astits.Demuxer
	ptsInterceptor *ptsInterceptor
	pending        []*robustDemuxerData
	pendingErr     error

	reportedDropped uint64
}

// DroppedSections returns the number of captured private sections that have been dropped
// because they were too short to hold a CRC or because the capture buffer was full.
func (d *robustDemuxer) DroppedSections() uint64 {
	return d.ptsInterceptor.droppedSections
}

func (d *robustDemuxer) initialize() {
	if d.OnDecodeError == nil {
		d.OnDecodeError = func(_ error) {}
	}

	errorWrapper := &errorWrapper{R: d.R}
	d.ptsInterceptor = &ptsInterceptor{R: errorWrapper}

	d.newDemuxer()
}

func (d *robustDemuxer) newDemuxer() {
	d.dem = astits.NewDemuxer(
		context.Background(),
		d.ptsInterceptor,
		astits.DemuxerOptPacketSize(packetSize),
		astits.DemuxerOptPacketSkipper(func(p *astits.Packet) bool {
			if skip, err := d.ptsInterceptor.skip(p); skip {
				if err != nil {
					d.OnDecodeError(err)
				}
				return true
			}

			if err := d.ptsInterceptor.hold(p); err != nil {
				d.ptsInterceptor.pendingErr = err
			}

			return false
		}),
	)
}

// enablePSICapture makes the demuxer keep the raw PMT of each program.
func (d *robustDemuxer) enablePSICapture() {
	d.ptsInterceptor.capturePSI = true
	d.ptsInterceptor.pmtAsms = make(map[uint16]*sectionAssembler)
	d.ptsInterceptor.rawPMTs = make(map[uint16][]byte)
}

// watchContinuity makes the demuxer track packet losses of a PID.
func (d *robustDemuxer) watchContinuity(pid uint16) {
	if d.ptsInterceptor.continuity == nil {
		d.ptsInterceptor.continuity = make(map[uint16]*continuityState)
	}
	d.ptsInterceptor.continuity[pid] = &continuityState{}
}

// lossNear tells whether packets of a PID have been lost in or before one of its last two PES packets.
func (d *robustDemuxer) lossNear(pid uint16) bool {
	st, ok := d.ptsInterceptor.continuity[pid]
	return ok && (st.lost || st.history[0] || st.history[1])
}

// captureSections makes the demuxer return the sections that are carried by the given PIDs.
// They are returned in robustDemuxerData.Section, in the order they are received,
// and with the PTS of the last PES that preceded them.
func (d *robustDemuxer) captureSections(pids []uint16) {
	d.ptsInterceptor.sectionAsms = make(map[uint16]*sectionAssembler)
	for _, pid := range pids {
		d.ptsInterceptor.sectionAsms[pid] = &sectionAssembler{}
	}
}

func (d *robustDemuxer) nextData() (*robustDemuxerData, error) {
	if len(d.pending) != 0 {
		data := d.pending[0]
		d.pending = d.pending[1:]
		return data, nil
	}

	if d.pendingErr != nil {
		return nil, d.pendingErr
	}

	data, err := d.nextDataInner()

	if n := d.ptsInterceptor.droppedSections; n != d.reportedDropped {
		d.OnDecodeError(fmt.Errorf("dropped %d private sections (too short or buffer full)", n-d.reportedDropped))
		d.reportedDropped = n
	}

	// sections completed while reading are returned after the data (that is a PES
	// completed by the packets that have just been read) and before an error.
	if len(d.ptsInterceptor.sections) != 0 {
		d.pending = d.pending[:0]
		for _, sec := range d.ptsInterceptor.sections {
			d.pending = append(d.pending, &robustDemuxerData{
				lastPTS: sec.lastPTS,
				PID:     sec.pid,
				Section: sec.data,
			})
		}
		d.ptsInterceptor.sections = nil
		d.ptsInterceptor.sectionBytes = 0

		if err != nil {
			d.pendingErr = err
			data = d.pending[0]
			d.pending = d.pending[1:]
			return data, nil
		}
	}

	return data, err
}

func (d *robustDemuxer) nextDataInner() (*robustDemuxerData, error) {
	for {
		data, err := d.dem.NextData()
		if err != nil {
			// astits.ErrNoMorePackets / io.EOF: this is fatal.
			if errors.Is(err, astits.ErrNoMorePackets) {
				return nil, io.EOF // convert back to io.EOF.
			}

			// error from underlying reader: this is fatal.
			if w, ok := errors.AsType[*wrappedError](err); ok {
				return nil, w.w
			}

			// error from MPEG-TS demuxer: this is not fatal.
			d.OnDecodeError(err)
			continue
		}

		if pids := d.ptsInterceptor.declare(data); pids != nil {
			// a PID that carried something else is now a PMT PID, and astits would parse the data
			// that it holds as a table. There is no way to discard the data of a single PID:
			// discard the demuxer, that learns the tables again from their next repetition.
			d.OnDecodeError(fmt.Errorf("discarding unfinished data, since PIDs %v became PMT PIDs", pids))
			d.ptsInterceptor.reset()
			d.newDemuxer()
		}

		return &robustDemuxerData{
			lastPTS: func() *int64 {
				if d.ptsInterceptor.hasLastPTS {
					pts := d.ptsInterceptor.lastPTS
					return &pts
				}
				return nil
			}(),
			PID: data.PID,
			PMT: data.PMT,
			PES: data.PES,
		}, nil
	}
}
