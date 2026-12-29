package h265

import (
	mathbits "math/bits"
	"testing"

	"github.com/bluenviron/mediacommon/v2/pkg/bits"
	"github.com/stretchr/testify/require"
)

// limitsSPS builds a minimal SPS with the given log2_max_pic_order_cnt_lsb_minus4.
func limitsSPS(log2POCLsb uint32) []byte {
	buf := make([]byte, 64)
	pos := 0
	bits.WriteBitsUnsafe(buf, &pos, 1, 8) // vps_id, max_sub_layers_minus1, nesting
	bits.WriteBitsUnsafe(buf, &pos, 0x01, 8)
	bits.WriteBitsUnsafe(buf, &pos, 0x60000000, 32)
	bits.WriteBitsUnsafe(buf, &pos, 0x9000, 16)
	bits.WriteBitsUnsafe(buf, &pos, 0, 32)
	bits.WriteBitsUnsafe(buf, &pos, 93, 8) // level_idc
	for _, v := range []uint32{0, 1, 320, 240} {
		writeGolomb(buf, &pos, v) // id, chroma_format_idc, width, height
	}
	bits.WriteFlagUnsafe(buf, &pos, false) // conformance_window_flag
	writeGolomb(buf, &pos, 0)
	writeGolomb(buf, &pos, 0)
	writeGolomb(buf, &pos, log2POCLsb)
	bits.WriteFlagUnsafe(buf, &pos, true)
	for range 9 {
		writeGolomb(buf, &pos, 0)
	}
	for range 4 {
		bits.WriteFlagUnsafe(buf, &pos, false) // scaling_list, amp, sao, pcm
	}
	writeGolomb(buf, &pos, 0) // num_short_term_ref_pic_sets
	for range 4 {
		bits.WriteFlagUnsafe(buf, &pos, false) // long_term, mvp, smoothing, VUI
	}
	bits.WriteFlagUnsafe(buf, &pos, true) // stop bit

	// insert emulation prevention bytes
	ret := []byte{0x42, 0x01}
	zeros := 0
	for _, b := range buf[:(pos+7)/8] {
		if zeros >= 2 && b <= 3 {
			ret = append(ret, 3)
			zeros = 0
		}
		if b == 0 {
			zeros++
		} else {
			zeros = 0
		}
		ret = append(ret, b)
	}
	return ret
}

func TestSPSUnmarshalLog2Limits(t *testing.T) {
	var sps SPS
	require.NoError(t, sps.Unmarshal(limitsSPS(12)))
	require.Equal(t, uint32(12), sps.Log2MaxPicOrderCntLsbMinus4)

	for _, v := range []uint32{13, 60, 0x7FFFFFFF, 0xFFFFFFF0, 0xFFFFFFFC} {
		require.EqualError(t, sps.Unmarshal(limitsSPS(v)), "invalid log2_max_pic_order_cnt_lsb_minus4")
	}
}

func writeGolomb(buf []byte, pos *int, v uint32) {
	n := mathbits.Len64(uint64(v) + 1)
	bits.WriteBitsUnsafe(buf, pos, 0, n-1)
	bits.WriteBitsUnsafe(buf, pos, uint64(v)+1, n)
}
