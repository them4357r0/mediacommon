package mpegts

import (
	"bytes"
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mpegts/codecs"
)

// packets of a PES packet with unbounded length, that carries the given data.
func audioTestPES(pid uint16, data []byte, cc *int) []byte {
	// PTS 1
	data = append([]byte{0, 0, 1, 0xBD, 0, 0, 0x80, 0x80, 5, 0x21, 0, 1, 0, 3}, data...)
	var out []byte
	for first := true; len(data) != 0; first = false {
		p := bytes.Repeat([]byte{0xFF}, packetSize)
		p[0] = syncByte
		setHeader(p, int(pid), first, *cc)
		*cc++
		n := min(len(data), packetSize-4)
		if n < packetSize-4 { // stuffing in the adaptation field
			p[3] |= 0x20
			p[4] = byte(packetSize - 5 - n)
			if p[4] != 0 {
				p[5] = 0
			}
		}
		copy(p[packetSize-n:], data[:n])
		data = data[n:]
		out = append(out, p...)
	}
	return out
}

func TestReaderAudioPESSize(t *testing.T) {
	for _, ca := range []struct {
		name  string
		codec codecs.Codec
		unit  []byte // the smallest access unit
	}{
		{"opus", &codecs.Opus{ChannelCount: 2}, []byte{0x7f, 0xe0, 1, 0}},
		{"mpeg4 audio", &codecs.MPEG4Audio{}, []byte{0xff, 0xf1, 0x4c, 0x80, 0x01, 0x1f, 0xfc, 0x21}},
		{"mpeg4 audio latm", &codecs.MPEG4AudioLATM{}, []byte{0x56, 0xe0, 0}},
	} {
		t.Run(ca.name, func(t *testing.T) {
			track := &Track{PID: 256, Codec: ca.codec}
			if ca.name == "mpeg4 audio" {
				track.Codec = &codecs.MPEG4Audio{Config: mpeg4audio.AudioSpecificConfig{
					Type:          mpeg4audio.ObjectTypeAACLC,
					SampleRate:    48000,
					ChannelConfig: 2,
				}}
			}

			var buf bytes.Buffer
			w := &Writer{W: &buf, Tracks: []*Track{track}}
			require.NoError(t, w.Initialize())
			_, err := w.WriteTables()
			require.NoError(t, err)

			largest := bytes.Repeat(ca.unit, maxAudioPESDataSize/len(ca.unit))

			cc := 0
			in := buf.Bytes()
			in = append(in, audioTestPES(256, largest, &cc)...)
			in = append(in, audioTestPES(256, bytes.Repeat(ca.unit, maxAudioPESDataSize/len(ca.unit)+1), &cc)...)
			in = append(in, audioTestPES(256, largest, &cc)...)

			r := &Reader{R: bytes.NewReader(in)}
			require.NoError(t, r.Initialize())

			var counts []int
			count := func(n int) error {
				counts = append(counts, n)
				return nil
			}
			switch ca.name {
			case "opus":
				r.OnDataOpus(r.Tracks()[0], func(_ int64, p [][]byte) error { return count(len(p)) })
			case "mpeg4 audio":
				r.OnDataMPEG4Audio(r.Tracks()[0], func(_ int64, p [][]byte) error { return count(len(p)) })
			default:
				r.OnDataMPEG4AudioLATM(r.Tracks()[0], func(_ int64, p [][]byte) error { return count(len(p)) })
			}

			var errs []string
			r.OnDecodeError(func(err error) { errs = append(errs, err.Error()) })

			for err == nil {
				err = r.Read()
			}
			require.Equal(t, io.EOF, err)

			n := maxAudioPESDataSize / len(ca.unit)
			require.Equal(t, []int{n, n}, counts)
			require.Len(t, errs, 1)
			require.Contains(t, errs[0], "audio PES data size")
		})
	}
}
