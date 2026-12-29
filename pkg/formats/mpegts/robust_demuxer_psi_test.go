package mpegts

import (
	"bytes"
	"io"
	"runtime"
	"strings"
	"testing"

	"github.com/asticode/go-astits"
	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mpegts/codecs"
)

func psiTestSection(tableID byte, body []byte) []byte {
	l := len(body) + 4
	sec := append([]byte{tableID, 0xB0 | byte(l>>8), byte(l)}, body...)
	crc := crc32MPEG(sec)
	return append(sec, byte(crc>>24), byte(crc>>16), byte(crc>>8), byte(crc))
}

// an SDT section with a service and many empty descriptors.
func psiTestSDT() []byte {
	const size = 4000
	body := []byte{0, 1, 0xC1, 0, 0, 0, 1, 0xFF, 0, 1, 0xFC, 0x80 | byte(size>>8), byte(size & 0xFF)}
	for range size / 2 {
		body = append(body, 0x10, 0)
	}
	return psiTestSection(0x42, body)
}

// packets of a unit that carries the given sections.
func psiTestUnit(pid int, sections []byte, cc *int) []byte {
	var out []byte
	for first := true; len(sections) != 0; first = false {
		p := bytes.Repeat([]byte{0xFF}, packetSize)
		p[0] = syncByte
		setHeader(p, pid, first, *cc)
		*cc++
		pos := 4
		if first {
			p[4] = 0 // pointer_field
			pos++
		}
		sections = sections[copy(p[pos:], sections):]
		out = append(out, p...)
	}
	return out
}

func allocated(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// a stream with a H264 track with the given PID, split after the tables and the first frame.
func psiTestStream(t *testing.T, pid uint16) ([]byte, []byte) {
	var buf bytes.Buffer
	track := &Track{PID: pid, Codec: &codecs.H264{}}
	w := &Writer{W: &buf, Tracks: []*Track{track}}
	require.NoError(t, w.Initialize())

	write := func(i int64) {
		require.NoError(t, w.WriteH264(track, i*3000, i*3000, [][]byte{{5, byte(i)}}))
	}

	write(1)
	n := buf.Len()
	write(2)
	write(3)

	return append([]byte(nil), buf.Bytes()[:n]...), append([]byte(nil), buf.Bytes()[n:]...)
}

func readAllH264(t *testing.T, in []byte) (int, []string, error) {
	r := &Reader{R: bytes.NewReader(in)}
	require.NoError(t, r.Initialize())

	var errs []string
	r.OnDecodeError(func(err error) { errs = append(errs, err.Error()) })

	frames := 0
	r.OnDataH264(r.Tracks()[0], func(_ int64, _ int64, _ [][]byte) error {
		frames++
		return nil
	})

	for {
		err := r.Read()
		if err != nil {
			return frames, errs, err
		}
	}
}

func TestReaderTableUnits(t *testing.T) {
	sdt := psiTestSDT()
	large := bytes.Repeat(sdt, 1024*1024/len(sdt))

	for _, ca := range []struct {
		name string
		pid  int
		err  string
	}{
		{"pat", pidPAT, "table data of PID 0 exceeds 65536 bytes, dropping it"},
		{"pmt", writerPMTPID, "table data of PID 4096 exceeds 65536 bytes, dropping it"},
		{"nit", 0x10, ""},
		{"sdt", 0x11, ""},
		{"eit", 0x12, ""},
		{"rst", 0x13, ""},
		{"tdt", 0x14, ""},
		{"dit", 0x1e, ""},
		{"sit", 0x1f, ""},
	} {
		for _, followed := range []bool{true, false} {
			t.Run(ca.name+map[bool]string{true: "_followed", false: "_last"}[followed], func(t *testing.T) {
				head, tail := psiTestStream(t, 256)
				cc := 1

				in := append(head, psiTestUnit(ca.pid, large, &cc)...)
				if followed {
					in = append(in, psiTestUnit(ca.pid, sdt, &cc)...)
				}
				in = append(in, tail...)

				var frames int
				var errs []string
				var err error
				n := allocated(func() {
					frames, errs, err = readAllH264(t, in)
				})

				// parsing the large unit allocates more than 100 MiB.
				require.Less(t, n, uint64(32*1024*1024))

				require.Equal(t, io.EOF, err)
				require.Equal(t, 3, frames)

				// once for the unit
				count := 0
				for _, e := range errs {
					if strings.Contains(e, "exceeds") {
						require.Equal(t, ca.err, e)
						count++
					}
				}
				if ca.err != "" {
					require.Equal(t, 1, count)
				} else {
					require.Zero(t, count)
				}
			})
		}
	}
}

// packets of a PID can be received before the PAT that declares it as a PMT PID: this happens when a PID
// changes its role. Data that is too large to be a table is discarded, and the tables are read again.
func TestRobustDemuxerTableUnitBeforePAT(t *testing.T) {
	sdt := psiTestSDT()
	large := bytes.Repeat(sdt, 1024*1024/len(sdt))
	pat := psiTestSection(tableIDPAT, []byte{0, 1, 0xC1, 0, 0, 0, 1, 0xE1, 0x00})
	pmt := psiTestSection(tableIDPMT, []byte{0, 1, 0xC1, 0, 0, 0xE1, 0x01, 0xF0, 0, 0x1B, 0xE1, 0x01, 0xF0, 0})

	for _, followed := range []bool{true, false} {
		cc := 1
		patCC := 1
		in := psiTestUnit(256, large, &cc)
		in = append(in, psiTestUnit(pidPAT, pat, &patCC)...)
		if followed {
			in = append(in, psiTestUnit(pidPAT, pat, &patCC)...)
			in = append(in, psiTestUnit(256, pmt, &cc)...)
		}

		var errs []string
		pmts := 0
		var err error
		n := allocated(func() {
			d := &robustDemuxer{
				R:             bytes.NewReader(in),
				OnDecodeError: func(err error) { errs = append(errs, err.Error()) },
			}
			d.initialize()

			for err == nil {
				var data *robustDemuxerData
				data, err = d.nextData()
				if err == nil && data.PMT != nil {
					pmts++
				}
			}
		})

		require.Equal(t, io.EOF, err)
		require.Equal(t, []string{"discarding unfinished data, since PIDs [256] became PMT PIDs"}, errs)
		require.Equal(t, followed, pmts == 1)
		require.Less(t, n, uint64(32*1024*1024))
	}
}

// a unit with the largest number of sections that fits into the limit is parsed.
func TestRobustDemuxerTableUnitWithinLimit(t *testing.T) {
	pmt := []byte{0, 1, 0xC1, 0, 0, 0xE1, 0x00, 0xF0, 0, 0x1B, 0xE1, 0x01, 0xF0, 0}
	for len(pmt) < 905 {
		pmt = append(pmt, 0x1B, 0xE1, 0x01, 0xF0, 0)
	}
	sec := psiTestSection(tableIDPMT, pmt)
	// with an even length, a section never ends at the end of a packet, where astits would parse the unit.
	require.Zero(t, len(sec)%2)
	count := (maxPSIUnitBytes / packetSize) * (packetSize - 4) / len(sec)
	pat := psiTestSection(tableIDPAT, []byte{0, 1, 0xC1, 0, 0, 0, 1, 0xF0, 0x00})

	patCC := 0
	cc := 0
	in := psiTestUnit(pidPAT, pat, &patCC)
	in = append(in, psiTestUnit(writerPMTPID, bytes.Repeat(sec, count), &cc)...)

	d := &robustDemuxer{R: bytes.NewReader(in)}
	d.initialize()

	pmts := 0
	for {
		data, err := d.nextData()
		if err != nil {
			require.Equal(t, io.EOF, err)
			break
		}
		if data.PMT != nil {
			pmts++
		}
	}

	require.Greater(t, count, 16)
	require.Equal(t, count, pmts)
}

// a track can use a PID that is otherwise used by DVB tables, and its packets can precede the PMT.
func TestReaderTrackOnDVBPID(t *testing.T) {
	head, tail := psiTestStream(t, 0x11)

	// PAT and PMT are the first two packets
	early := append([]byte(nil), head[2*packetSize:]...)

	in := append(append(append([]byte(nil), early...), head[:2*packetSize]...), tail...)

	frames, _, err := readAllH264(t, in)
	require.Equal(t, io.EOF, err)
	require.Equal(t, 3, frames)

	frames, _, err = readAllH264(t, append(head, tail...))
	require.Equal(t, io.EOF, err)
	require.Equal(t, 3, frames)
}

// the configuration of some codecs is read from the first packets, during the initialization.
func TestReaderProbedTrackOnDVBPID(t *testing.T) {
	var buf bytes.Buffer
	track := &Track{PID: 0x11, Codec: &codecs.MPEG4Audio{
		Config: mpeg4audio.AudioSpecificConfig{
			Type:          mpeg4audio.ObjectTypeAACLC,
			SampleRate:    48000,
			ChannelConfig: 2,
		},
	}}
	w := &Writer{W: &buf, Tracks: []*Track{track}}
	require.NoError(t, w.Initialize())
	require.NoError(t, w.WriteMPEG4Audio(track, 0, [][]byte{{1, 2, 3, 4}}))
	require.NoError(t, w.WriteMPEG4Audio(track, 3000, [][]byte{{1, 2, 3, 4}}))

	r := &Reader{R: &buf}
	require.NoError(t, r.Initialize())
	require.IsType(t, &codecs.MPEG4Audio{}, r.Tracks()[0].Codec)
}

// packets of a track on a DVB PID can precede the PMT, but a large unit is not parsed as a table.
// The units that follow it are kept.
func TestReaderTableUnitOnDVBTrackPID(t *testing.T) {
	sdt := psiTestSDT()
	// the initialization reads at most 1 MiB
	large := bytes.Repeat(sdt, 900*1000/len(sdt))
	head, tail := psiTestStream(t, 0x11)

	// the first frame precedes the PAT and the PMT, that are the first two packets
	early := head[2*packetSize:]

	// the continuity counter of the large unit is followed by the one of the first frame, otherwise
	// astits would discard the unit instead of parsing it
	cc := 0
	count := len(psiTestUnit(0x11, large, &cc)) / packetSize
	cc = int(early[3]&0x0F) - count&0x0F + 16

	in := psiTestUnit(0x11, large, &cc)
	in = append(in, early...)
	in = append(in, head[:2*packetSize]...)
	in = append(in, tail...)

	var frames int
	var err error
	n := allocated(func() {
		frames, _, err = readAllH264(t, in)
	})

	require.Equal(t, io.EOF, err)
	require.Equal(t, 3, frames)
	require.Less(t, n, uint64(32*1024*1024))
}

// a PID that was a PMT PID can carry video afterwards: astits still considers it a table, and its
// large units must not stop the other tracks.
func TestReaderPMTPIDBecomesVideo(t *testing.T) {
	head, tail := psiTestStream(t, 256)

	cc := 1
	in := head
	for range 5 {
		in = append(in, psiTestUnit(writerPMTPID, make([]byte, 200000), &cc)...)
		// a repetition of the PAT, while the data of the unit is held
		in = append(in, head[:packetSize]...)
	}
	in = append(in, tail...)

	frames, errs, err := readAllH264(t, in)
	require.Equal(t, io.EOF, err)
	require.Equal(t, 3, frames)

	count := 0
	for _, e := range errs {
		if strings.Contains(e, "exceeds") {
			count++
		}
	}
	require.Equal(t, 5, count)
	require.NotContains(t, strings.Join(errs, "\n"), "discarding")
}

// the PIDs declared by the previous tables are forgotten together with the demuxer.
func TestRobustDemuxerDeclaredPIDsAfterRoleChange(t *testing.T) {
	pat1 := psiTestSection(tableIDPAT, []byte{0, 1, 0xC1, 0, 0, 0, 1, 0xE2, 0x00})
	pmt1 := psiTestSection(tableIDPMT, []byte{0, 1, 0xC1, 0, 0, 0xE1, 0x01, 0xF0, 0, 0x1B, 0xE1, 0x01, 0xF0, 0})
	pat2 := psiTestSection(tableIDPAT, []byte{0, 1, 0xC3, 0, 0, 0, 1, 0xE1, 0x01})

	patCC := 0
	pmtCC := 0
	cc := 0
	in := psiTestUnit(pidPAT, pat1, &patCC)
	in = append(in, psiTestUnit(0x200, pmt1, &pmtCC)...)
	in = append(in, psiTestUnit(0x101, make([]byte, 2*maxPSIUnitBytes), &cc)...)
	in = append(in, psiTestUnit(pidPAT, pat2, &patCC)...)

	d := &robustDemuxer{R: bytes.NewReader(in)}
	d.initialize()

	_, err := d.nextData()
	require.NoError(t, err)
	_, err = d.nextData()
	require.NoError(t, err)
	require.Equal(t, map[uint16]bool{0x200: true}, d.ptsInterceptor.pmtPIDs)
	require.Equal(t, map[uint16]bool{0x101: true}, d.ptsInterceptor.esPIDs)

	_, err = d.nextData()
	require.NoError(t, err)
	require.Empty(t, d.ptsInterceptor.pmtPIDs)
	require.Empty(t, d.ptsInterceptor.esPIDs)
}

// a PMT PID can be in the range of the DVB tables.
func TestReaderPMTOnDVBPID(t *testing.T) {
	pat := psiTestSection(tableIDPAT, []byte{0, 1, 0xC1, 0, 0, 0, 1, 0xE0, 0x11})
	pmt := psiTestSection(tableIDPMT, []byte{0, 1, 0xC1, 0, 0, 0xE1, 0x00, 0xF0, 0, 0x1B, 0xE1, 0x00, 0xF0, 0})

	patCC := 0
	pmtCC := 0
	in := psiTestUnit(pidPAT, pat, &patCC)
	in = append(in, psiTestUnit(0x11, pmt, &pmtCC)...)

	r := &Reader{R: bytes.NewReader(in)}
	require.NoError(t, r.Initialize())
	require.Equal(t, uint16(256), r.Tracks()[0].PID)
}

// program number 0 declares the PID of the NIT, not a PMT PID.
func TestRobustDemuxerNetworkPID(t *testing.T) {
	pat := psiTestSection(tableIDPAT, []byte{0, 1, 0xC1, 0, 0, 0, 0, 0xE0, 0x20})

	patCC := 0
	cc := 0
	in := psiTestUnit(pidPAT, pat, &patCC)
	in = append(in, psiTestUnit(0x20, bytes.Repeat([]byte{1}, 2*maxPSIUnitBytes), &cc)...)

	require.Equal(t, io.EOF, drain(bytes.NewReader(in)))
}

func TestPTSInterceptorSkipRange(t *testing.T) {
	r := &ptsInterceptor{}

	for pid, skipped := range map[uint16]bool{
		0x01: false, 0x0F: false, 0x10: true, 0x14: true, 0x15: false,
		0x1D: false, 0x1E: true, 0x1F: true, 0x20: false,
	} {
		got, err := r.skip(&astits.Packet{Header: astits.PacketHeader{PID: pid}})
		require.NoError(t, err)
		require.Equal(t, skipped, got, "PID %d", pid)
	}
}
