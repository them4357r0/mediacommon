package mpegts

import (
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

// generatedPackets produces TS packets without keeping them in memory.
type generatedPackets struct {
	n    int
	max  int
	fill func(i int, pkt []byte)
}

func (g *generatedPackets) Read(p []byte) (int, error) {
	if g.n == g.max {
		return 0, io.EOF
	}
	clear(p)
	p[0] = syncByte
	g.fill(g.n, p)
	g.n++
	return packetSize, nil
}

func setHeader(p []byte, pid int, pusi bool, cc int) {
	p[1] = byte(pid >> 8)
	p[2] = byte(pid)
	p[3] = 0x10 | byte(cc&0x0F)
	if pusi {
		p[1] |= 0x40
	}
}

func drain(r io.Reader) error {
	d := &robustDemuxer{R: r}
	d.initialize()
	for {
		_, err := d.nextData()
		if err != nil {
			return err
		}
	}
}

func TestRobustDemuxerPendingLimit(t *testing.T) {
	perPID := maxPendingPIDBytes / packetSize

	for _, ca := range []struct {
		name string
		pids int
		err  string
	}{
		{"one PID", 1, "unfinished data of PID 256 exceeds 16777216 bytes"},
		{"several PIDs", 4, "unfinished data of all PIDs exceeds 33554432 bytes"},
	} {
		t.Run(ca.name, func(t *testing.T) {
			g := &generatedPackets{max: 10 * perPID, fill: func(i int, p []byte) {
				setHeader(p, 256+i%ca.pids, false, i/ca.pids)
			}}
			require.EqualError(t, drain(g), ca.err)
			require.LessOrEqual(t, g.n, maxPendingBytes/packetSize+1)
		})
	}
}

func TestRobustDemuxerPendingReleased(t *testing.T) {
	perPID := maxPendingPIDBytes / packetSize

	for _, ca := range []struct {
		name string
		fill func(i int, p []byte)
	}{
		{"payload unit start", func(i int, p []byte) {
			setHeader(p, 256, i%(perPID/2) == 0, i)
		}},
		{"lost packets", func(i int, p []byte) {
			setHeader(p, 256, false, i+i/(perPID/2))
		}},
		{"null packets", func(i int, p []byte) {
			setHeader(p, pidNull, false, i)
		}},
		{"without payload", func(_ int, p []byte) {
			setHeader(p, 256, false, 0)
			p[3] = 0x20
			p[4] = packetSize - 5
		}},
	} {
		t.Run(ca.name, func(t *testing.T) {
			g := &generatedPackets{max: 3 * perPID, fill: ca.fill}
			require.ErrorIs(t, drain(g), io.EOF)
		})
	}
}
