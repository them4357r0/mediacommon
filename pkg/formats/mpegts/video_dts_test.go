package mpegts_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/mpegts"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mpegts/codecs"
)

func TestMPEG1VideoDTSRoundTrip(t *testing.T) {
	// decoding order I P B B, then a B field pair split in two PES packets
	in := [][2]int64{{3600, 0}, {14400, 3600}, {7200, 7200}, {10800, 10800}, {18000, 14400}, {19800, 16200}}

	track := &mpegts.Track{Codec: &codecs.MPEG1Video{}}
	var buf bytes.Buffer
	w := &mpegts.Writer{W: &buf, Tracks: []*mpegts.Track{track}}
	require.NoError(t, w.Initialize())

	for i, v := range in {
		require.NoError(t, w.WriteMPEG1Video2(track, v[0], v[1], []byte{0, 0, 1, 0, byte(i)}))
	}

	for _, legacy := range []bool{false, true} {
		r := &mpegts.Reader{R: bytes.NewReader(buf.Bytes())}
		require.NoError(t, r.Initialize())

		var out [][2]int64
		if legacy {
			r.OnDataMPEG1Video(r.Tracks()[0], func(pts int64, _ []byte) error {
				out = append(out, [2]int64{pts, 0})
				return nil
			})
		} else {
			r.OnDataMPEG1Video2(r.Tracks()[0], func(pts int64, dts int64, _ []byte) error {
				out = append(out, [2]int64{pts, dts})
				return nil
			})
		}

		for r.Read() == nil {
		}

		require.GreaterOrEqual(t, len(out), len(in)-1)
		for i, v := range out {
			require.Equal(t, in[i][0], v[0])
			if !legacy {
				require.Equal(t, in[i][1], v[1])
			}
		}
	}
}
