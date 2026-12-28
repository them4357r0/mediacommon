package mpegts

import (
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/asticode/go-astits"
	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
)

// 1920x1088, High profile, frame_mbs_only_flag = 0
var testFieldSPS = []byte{
	0x67, 0x64, 0x00, 0x28, 0xac, 0xd9, 0x40, 0x78, 0x04, 0x4f, 0xde, 0x02, 0x20, 0x00, 0x00, 0x03,
	0x00, 0x20, 0x00, 0x00, 0x06, 0x4c, 0x4c, 0x00, 0x05, 0xb8, 0xd8, 0x00, 0x0b, 0x71, 0xbc, 0x92,
	0x60, 0x1f, 0x16, 0x2d, 0x96,
}

type bitWriter struct {
	b []byte
	n int
}

func (w *bitWriter) put(v uint32, n int) {
	for i := n - 1; i >= 0; i-- {
		if w.n%8 == 0 {
			w.b = append(w.b, 0)
		}
		w.b[w.n/8] |= byte(v>>i&1) << (7 - w.n%8)
		w.n++
	}
}

// fieldSlice builds a slice of a field picture.
func fieldSlice(t *testing.T, frameNum uint32, bottom bool) []byte {
	var sps h264.SPS
	require.NoError(t, sps.Unmarshal(testFieldSPS))

	w := &bitWriter{}
	w.put(1, 1)    // first_mb_in_slice = 0
	w.put(0x08, 7) // slice_type = 7
	w.put(1, 1)    // pic_parameter_set_id = 0
	w.put(frameNum, int(sps.Log2MaxFrameNumMinus4+4))
	w.put(1, 1) // field_pic_flag
	if bottom {
		w.put(1, 1)
	} else {
		w.put(0, 1)
	}
	w.put(0x5555, 16)

	return append([]byte{0x41}, w.b...)
}

func annexb(nalus ...[]byte) []byte {
	var out []byte
	for _, n := range nalus {
		out = append(out, 0, 0, 0, 1)
		out = append(out, n...)
	}
	return out
}

var testAUD = []byte{0x09, 0xf0}

func mpeg2Picture(tref int, structure byte) []byte {
	return []byte{
		0, 0, 1, 0x00, byte(tref >> 2), byte(tref<<6) | 0x08, 0xff, 0xf8,
		0, 0, 1, 0xb5, 0x8f, 0xff, 0xf0 | structure, 0x00, 0x00,
		0, 0, 1, 0x01, 0x12, 0x34,
	}
}

type testPES struct {
	pts  int64 // -1: no PTS
	data []byte
}

func buildTS(t *testing.T, streamType astits.StreamType, units []testPES) []byte {
	var buf bytes.Buffer
	mux := astits.NewMuxer(context.Background(), &buf)
	require.NoError(t, mux.AddElementaryStream(astits.PMTElementaryStream{
		ElementaryPID: 256,
		StreamType:    streamType,
	}))
	mux.SetPCRPID(256)

	for _, u := range units {
		oh := &astits.PESOptionalHeader{MarkerBits: 2}
		if u.pts >= 0 {
			oh.PTSDTSIndicator = astits.PTSDTSIndicatorOnlyPTS
			oh.PTS = &astits.ClockReference{Base: u.pts}
		}

		_, err := mux.WriteData(&astits.MuxerData{
			PID: 256,
			PES: &astits.PESData{
				Header: &astits.PESHeader{OptionalHeader: oh, StreamID: 0xe0},
				Data:   u.data,
			},
		})
		require.NoError(t, err)
	}

	return buf.Bytes()
}

type readUnit struct {
	pts  int64
	data []byte
}

func readVideo(t *testing.T, ts []byte, mpeg2 bool) ([]readUnit, int) {
	r := &Reader{R: bytes.NewReader(ts)}
	require.NoError(t, r.Initialize())

	var got []readUnit
	errs := 0
	r.OnDecodeError(func(_ error) { errs++ })

	if mpeg2 {
		r.OnDataMPEG1Video2(r.Tracks()[0], func(pts int64, _ int64, data []byte) error {
			got = append(got, readUnit{pts, data})
			return nil
		})
	} else {
		r.OnDataH264(r.Tracks()[0], func(pts int64, _ int64, au [][]byte) error {
			got = append(got, readUnit{pts, annexb(au...)})
			return nil
		})
	}

	for {
		err := r.Read()
		if err == io.EOF {
			return got, errs
		}
		require.NoError(t, err)
	}
}

func TestReaderFieldPairs(t *testing.T) {
	idr := annexb(testAUD, testFieldSPS, []byte{0x68, 0xce}, fieldSlice(t, 0, false))
	bot0 := annexb(testAUD, fieldSlice(t, 0, true))
	top1 := annexb(testAUD, fieldSlice(t, 1, false))
	bot1 := annexb(testAUD, fieldSlice(t, 1, true))
	frame := annexb(testAUD, []byte{0x41, 0x9a, 0x00})

	// expected output: the leading delimiter of the first field is removed by the H264 callback,
	// that of the second one while merging.
	first := func(d []byte) []byte { return d[6:] }
	pair := func(a, b []byte) []byte { return append(append([]byte{}, a[6:]...), b[6:]...) }

	for _, ca := range []struct {
		name  string
		units []testPES
		out   []readUnit
		errs  int
	}{
		{
			"second fields without PTS",
			[]testPES{{pts: 9000, data: idr}, {pts: -1, data: bot0}, {pts: 12600, data: top1}, {pts: -1, data: bot1}},
			[]readUnit{{9000, pair(idr, bot0)}, {12600, pair(top1, bot1)}},
			0,
		},
		{
			"second fields with PTS",
			[]testPES{{pts: 9000, data: idr}, {pts: 10800, data: bot0}, {pts: 12600, data: top1}, {pts: 14400, data: bot1}},
			[]readUnit{{9000, first(idr)}, {10800, first(bot0)}, {12600, first(top1)}, {14400, first(bot1)}},
			0,
		},
		{
			"stream starts without PTS",
			[]testPES{{pts: -1, data: bot0}, {pts: 9000, data: idr}, {pts: -1, data: bot0}},
			[]readUnit{{9000, pair(idr, bot0)}},
			1,
		},
		{
			"first field without the second",
			[]testPES{{pts: 9000, data: idr}, {pts: 12600, data: top1}},
			[]readUnit{{9000, first(idr)}, {12600, first(top1)}},
			0,
		},
		{
			"same parity is not a pair",
			[]testPES{{pts: 9000, data: idr}, {pts: -1, data: annexb(testAUD, fieldSlice(t, 0, false))}},
			[]readUnit{{9000, first(idr)}},
			1,
		},
		{
			"other frame_num is not a pair",
			[]testPES{{pts: 9000, data: idr}, {pts: -1, data: bot1}},
			[]readUnit{{9000, first(idr)}},
			1,
		},
		{
			"only the first PTS",
			[]testPES{{pts: 9000, data: idr}, {pts: -1, data: bot0}, {pts: -1, data: top1}, {pts: -1, data: bot1}},
			[]readUnit{{9000, pair(idr, bot0)}},
			2,
		},
		{
			// fields are not held after a second field with PTS, until one without PTS shows up
			"mixed",
			[]testPES{
				{pts: 9000, data: idr}, {pts: 10800, data: bot0},
				{pts: 12600, data: top1}, {pts: -1, data: bot1},
				{pts: 16200, data: top1}, {pts: -1, data: bot1},
			},
			[]readUnit{{9000, first(idr)}, {10800, first(bot0)}, {12600, first(top1)}, {16200, pair(top1, bot1)}},
			1,
		},
		{
			"frame pictures are not merged",
			[]testPES{{pts: 9000, data: annexb(testAUD, testFieldSPS, []byte{0x68, 0xce}, []byte{0x65, 0x88, 0x80})}, {pts: -1, data: frame}},
			[]readUnit{{9000, annexb(testFieldSPS, []byte{0x68, 0xce}, []byte{0x65, 0x88, 0x80})}},
			1,
		},
	} {
		t.Run(ca.name, func(t *testing.T) {
			got, errs := readVideo(t, buildTS(t, astits.StreamTypeH264Video, ca.units), false)
			require.Equal(t, ca.out, got)
			require.Equal(t, ca.errs, errs)
		})
	}
}

// a lost packet between the fields: the second field is not appended.
func TestReaderFieldPairLoss(t *testing.T) {
	long := func(s []byte) []byte { return append(append([]byte{}, s...), bytes.Repeat([]byte{0x55}, 600)...) }
	idr := annexb(testAUD, testFieldSPS, []byte{0x68, 0xce}, long(fieldSlice(t, 0, false)))
	bot0 := annexb(testAUD, long(fieldSlice(t, 0, true)))
	top1 := annexb(testAUD, long(fieldSlice(t, 1, false)))
	ts := buildTS(t, astits.StreamTypeH264Video, []testPES{{pts: 9000, data: idr}, {pts: -1, data: bot0}, {pts: 12600, data: top1}})

	// remove one video packet in the middle of the second field
	var pusi []int
	for i := 0; i+188 <= len(ts); i += 188 {
		if ts[i+1]&0x1f == 1 && ts[i+2] == 0 && ts[i+1]&0x40 != 0 {
			pusi = append(pusi, i)
		}
	}
	require.Len(t, pusi, 3)
	cut := pusi[1] + 188
	ts = append(ts[:cut:cut], ts[cut+188:]...)

	got, _ := readVideo(t, ts, false)
	require.NotEmpty(t, got)
	require.Equal(t, readUnit{9000, idr[6:]}, got[0])
}

// the tail of a PES packet is lost: the second field that follows does not have to belong
// to the first field that is being held.
func TestReaderFieldPairAfterLoss(t *testing.T) {
	long := func(s []byte) []byte { return append(append([]byte{}, s...), bytes.Repeat([]byte{0x55}, 600)...) }
	idr := annexb(testAUD, testFieldSPS, []byte{0x68, 0xce}, long(fieldSlice(t, 0, false)))
	other := annexb(testAUD, long(fieldSlice(t, 7, true)))
	bot0 := annexb(testAUD, long(fieldSlice(t, 0, true)))
	ts := buildTS(t, astits.StreamTypeH264Video, []testPES{{pts: 9000, data: idr}, {pts: 10800, data: other}, {pts: -1, data: bot0}})

	var pusi []int
	for i := 0; i+188 <= len(ts); i += 188 {
		if ts[i+1]&0x1f == 1 && ts[i+2] == 0 && ts[i+1]&0x40 != 0 {
			pusi = append(pusi, i)
		}
	}
	require.Len(t, pusi, 3)

	// drop the last video packet of the second PES packet
	cut := pusi[2] - 188
	for ts[cut+1]&0x1f != 1 || ts[cut+2] != 0 {
		cut -= 188
	}
	ts = append(ts[:cut:cut], ts[cut+188:]...)

	got, errs := readVideo(t, ts, false)
	require.Equal(t, []readUnit{{9000, idr[6:]}}, got)
	require.Positive(t, errs)
}

func TestReaderFieldPairsMPEG2(t *testing.T) {
	a, b := mpeg2Picture(5, 1), mpeg2Picture(5, 2)
	got, errs := readVideo(t, buildTS(t, astits.StreamTypeMPEG2Video, []testPES{{pts: 9000, data: a}, {pts: -1, data: b}}), true)
	require.Equal(t, []readUnit{{9000, append(append([]byte{}, a...), b...)}}, got)
	require.Equal(t, 0, errs)

	// neither a frame picture nor a PES packet that already has both fields gets a second field
	for _, ca := range []struct{ first, second []byte }{
		{mpeg2Picture(5, 3), b},
		{append(mpeg2Picture(5, 1), mpeg2Picture(5, 2)...), b},
		{append(mpeg2Picture(5, 1), mpeg2Picture(5, 2)...), a},
	} {
		got, errs = readVideo(t, buildTS(t, astits.StreamTypeMPEG2Video,
			[]testPES{{pts: 9000, data: ca.first}, {pts: -1, data: ca.second}}), true)
		require.Equal(t, []readUnit{{9000, ca.first}}, got)
		require.Equal(t, 1, errs)
	}
}

// videoStarts returns the position of the packets that start a PES packet of the video PID.
func videoStarts(ts []byte) []int {
	var ret []int
	for i := 0; i+188 <= len(ts); i += 188 {
		if ts[i+1]&0x1f == 1 && ts[i+2] == 0 && ts[i+1]&0x40 != 0 {
			ret = append(ret, i)
		}
	}
	return ret
}

// adaptationOnly is a video packet without payload.
func adaptationOnly(transportError bool, discontinuity bool) []byte {
	p := bytes.Repeat([]byte{0xff}, 188)
	copy(p, []byte{0x47, 0x01, 0x00, 0x20, 183, 0})
	if transportError {
		p[1] |= 0x80
	}
	if discontinuity {
		p[5] = 0x80
	}
	return p
}

func insertAt(ts []byte, pos int, p []byte) []byte {
	return append(append(append([]byte{}, ts[:pos]...), p...), ts[pos:]...)
}

type fieldTest struct {
	idr, bot0, top1 []byte
}

func newFieldTest(t *testing.T) fieldTest {
	long := func(s []byte) []byte { return append(append([]byte{}, s...), bytes.Repeat([]byte{0x55}, 600)...) }
	return fieldTest{
		idr:  annexb(testAUD, testFieldSPS, []byte{0x68, 0xce}, long(fieldSlice(t, 0, false))),
		bot0: annexb(testAUD, long(fieldSlice(t, 0, true))),
		top1: annexb(testAUD, long(fieldSlice(t, 1, false))),
	}
}

// packets that signal an error or a discontinuity between the fields.
func TestReaderFieldPairSignaledLoss(t *testing.T) {
	ft := newFieldTest(t)

	for _, ca := range []struct {
		name                          string
		transportError, discontinuity bool
	}{
		{"transport error indicator", true, false},
		{"discontinuity indicator", false, true},
	} {
		t.Run(ca.name, func(t *testing.T) {
			ts := buildTS(t, astits.StreamTypeH264Video,
				[]testPES{{pts: 9000, data: ft.idr}, {pts: -1, data: ft.bot0}, {pts: 12600, data: ft.top1}})
			ts = insertAt(ts, videoStarts(ts)[1], adaptationOnly(ca.transportError, ca.discontinuity))

			got, _ := readVideo(t, ts, false)
			require.Equal(t, readUnit{9000, ft.idr[6:]}, got[0])
		})
	}
}

// the loss precedes the second field, and another PES packet follows it.
func TestReaderFieldPairOlderLoss(t *testing.T) {
	ft := newFieldTest(t)
	ts := buildTS(t, astits.StreamTypeH264Video, []testPES{
		{pts: 9000, data: ft.idr},
		{pts: 10800, data: append(append([]byte{}, ft.top1...), bytes.Repeat([]byte{0x55}, 600)...)},
		{pts: -1, data: ft.bot0},
		{pts: 12600, data: ft.top1},
	})

	// drop the last video packet of the second PES packet
	cut := videoStarts(ts)[2] - 188
	for ts[cut+1]&0x1f != 1 || ts[cut+2] != 0 {
		cut -= 188
	}
	ts = append(ts[:cut:cut], ts[cut+188:]...)

	got, _ := readVideo(t, ts, false)
	require.Equal(t, []readUnit{{9000, ft.idr[6:]}, {12600, ft.top1[6:]}}, got)
}

// a second field with PES_packet_length is returned as soon as it is complete,
// before the next payload unit start.
func TestReaderFieldPairLossInBoundedPES(t *testing.T) {
	ft := newFieldTest(t)
	ts := buildTS(t, astits.StreamTypeH264Video, []testPES{{pts: 9000, data: ft.idr}, {pts: -1, data: ft.bot0}})

	start := videoStarts(ts)[1]
	payload := start + 4
	if ts[start+3]&0x20 != 0 {
		payload += 1 + int(ts[start+4])
	}
	n := 3 + int(ts[payload+8]) + len(ft.bot0)
	ts[payload+4], ts[payload+5] = byte(n>>8), byte(n)
	ts = insertAt(ts, start+188, adaptationOnly(false, true))

	got, _ := readVideo(t, ts, false)
	require.Equal(t, []readUnit{{9000, ft.idr[6:]}}, got)
}

func TestReaderFieldPairSizeBound(t *testing.T) {
	ft := newFieldTest(t)
	half := bytes.Repeat([]byte{0x55}, h264.MaxAccessUnitSize/2)
	first := append(append([]byte{}, ft.idr...), half...)
	second := append(append([]byte{}, ft.bot0...), half...)

	got, errs := readVideo(t, buildTS(t, astits.StreamTypeH264Video,
		[]testPES{{pts: 9000, data: first}, {pts: -1, data: second}}), false)
	require.Len(t, got, 1)
	require.Equal(t, len(first)-6, len(got[0].data))
	require.Equal(t, 1, errs)
}

// the program changes between the fields.
func TestReaderFieldPairProgramChange(t *testing.T) {
	ft := newFieldTest(t)

	var buf bytes.Buffer
	mux := astits.NewMuxer(context.Background(), &buf)
	require.NoError(t, mux.AddElementaryStream(astits.PMTElementaryStream{
		ElementaryPID: 256, StreamType: astits.StreamTypeH264Video,
	}))
	mux.SetPCRPID(256)

	write := func(pts int64, data []byte) {
		oh := &astits.PESOptionalHeader{MarkerBits: 2}
		if pts >= 0 {
			oh.PTSDTSIndicator = astits.PTSDTSIndicatorOnlyPTS
			oh.PTS = &astits.ClockReference{Base: pts}
		}
		_, err := mux.WriteData(&astits.MuxerData{PID: 256, PES: &astits.PESData{
			Header: &astits.PESHeader{OptionalHeader: oh, StreamID: 0xe0}, Data: data,
		}})
		require.NoError(t, err)
	}

	write(9000, ft.idr)
	write(-1, ft.bot0)
	require.NoError(t, mux.AddElementaryStream(astits.PMTElementaryStream{
		ElementaryPID: 257, StreamType: astits.StreamTypeAACAudio,
	}))
	_, err := mux.WriteTables()
	require.NoError(t, err)
	write(12600, ft.top1)

	got, _ := readVideo(t, buf.Bytes(), false)
	require.Equal(t, []readUnit{{9000, ft.idr[6:]}, {12600, ft.top1[6:]}}, got)
}
