package mpegts

import (
	"math/rand/v2"
	"reflect"
	"runtime"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
)

func privateField(v reflect.Value, name string) reflect.Value {
	f := v.FieldByName(name)
	return reflect.NewAt(f.Type(), unsafe.Pointer(f.UnsafeAddr())).Elem()
}

// retainedByAstits returns, by PID, the size of the packets referenced by the queues of astits,
// including the ones beyond the queue length, and the total capacity of the queues.
func retainedByAstits(d *robustDemuxer) (map[uint16]int, int) {
	pool := privateField(reflect.ValueOf(d.dem).Elem(), "packetPool").Elem()
	ret := make(map[uint16]int)
	slots := 0
	for it := privateField(pool, "b").MapRange(); it.Next(); {
		q := privateField(it.Value().Elem(), "q")
		all := q.Slice(0, q.Cap())
		n := 0
		for i := range all.Len() {
			if !all.Index(i).IsNil() {
				n++
			}
		}
		if n != 0 {
			ret[uint16(it.Key().Uint())] = n * packetSize
		}
		slots += q.Cap()
	}
	return ret, slots
}

// setRejectedAF writes an adaptation field that astits cannot parse.
func setRejectedAF(p []byte) {
	p[3] |= 0x20
	p[4], p[5], p[6] = 100, 0x02, 0xff
}

func TestRobustDemuxerPendingLimitRejectedPackets(t *testing.T) {
	perPID := maxPendingPIDBytes / packetSize

	cc := 0
	g := &generatedPackets{max: 10 * perPID, fill: func(i int, p []byte) {
		if i%(perPID/2) == perPID/2-1 {
			setHeader(p, 256, true, cc)
			setRejectedAF(p)
			return
		}
		setHeader(p, 256, false, cc)
		cc++
	}}
	require.EqualError(t, drain(g), "unfinished data of PID 256 exceeds 16777216 bytes")
	require.LessOrEqual(t, g.n, perPID+10)
}

// none of the generated units can be completed, therefore the count of each PID must be equal to
// the packets that astits references.
func TestRobustDemuxerPendingMatchesAstits(t *testing.T) {
	for seed := range uint64(50) {
		rnd := rand.New(rand.NewPCG(seed, 0)) //nolint:gosec
		ccs := make(map[int]int)
		d := &robustDemuxer{}

		check := func() {
			counted := make(map[uint16]int)
			total, retained := 0, 0
			for pid, u := range d.ptsInterceptor.pending {
				counted[pid] = u.retained
				total += u.memory()
			}
			held, slots := retainedByAstits(d)
			for _, v := range held {
				retained += v
			}
			require.Equal(t, held, counted, "seed %d", seed)
			require.Equal(t, total, d.ptsInterceptor.pendingSize, "seed %d", seed)
			require.GreaterOrEqual(t, total, retained+slots*8, "seed %d", seed)
		}

		d.R = &generatedPackets{max: 2000, fill: func(_ int, p []byte) {
			check()

			pid := 256 + rnd.IntN(3)
			switch rnd.IntN(10) {
			case 0: // duplicate
			case 1: // loss
				ccs[pid] += 2 + rnd.IntN(10)
			default:
				ccs[pid]++
			}
			setHeader(p, pid, rnd.IntN(20) == 0, ccs[pid])

			switch rnd.IntN(12) {
			case 0: // transport error
				p[1] |= 0x80
			case 1: // adaptation field only
				p[3] = p[3]&^0x10 | 0x20
				p[4] = packetSize - 5
			case 2: // discontinuity indicator
				p[3] |= 0x20
				p[4], p[5] = 1, 0x80
			case 3: // adaptation field without flags
				p[3] |= 0x20
			case 4:
				setRejectedAF(p)
			case 5: // invalid sync byte
				p[0] = 0
			}
		}}
		d.initialize()

		for {
			_, err := d.nextData()
			if err != nil {
				break
			}
		}
	}
}

// each PID fills its queue and then loses a packet, which empties the queue but releases nothing.
func gapOnEveryPID(perPID int) func(int, []byte) {
	return func(i int, p []byte) {
		cc := i % perPID
		if cc == perPID-1 {
			cc += 5
		}
		setHeader(p, 256+i/perPID, false, cc)
	}
}

func TestRobustDemuxerPendingLimitAfterLoss(t *testing.T) {
	var before, m runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	peak := before.HeapAlloc

	fill := gapOnEveryPID(5000)
	g := &generatedPackets{max: 100 * 5000, fill: func(i int, p []byte) {
		if i%10000 == 0 {
			runtime.GC()
			runtime.ReadMemStats(&m)
			peak = max(peak, m.HeapAlloc)
		}
		fill(i, p)
	}}

	require.EqualError(t, drain(g), "unfinished data of all PIDs exceeds 33554432 bytes")
	require.Less(t, peak-before.HeapAlloc, uint64(3*maxPendingBytes))
}

// the capacity of the queue survives a unit start, therefore it must be counted too.
func TestRobustDemuxerPendingLimitCapacity(t *testing.T) {
	const perPID = 60000
	g := &generatedPackets{max: 100 * perPID, fill: func(i int, p []byte) {
		setHeader(p, 256+i/perPID, i%perPID == perPID-1, i)
	}}
	require.EqualError(t, drain(g), "unfinished data of all PIDs exceeds 33554432 bytes")
}
