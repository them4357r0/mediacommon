package h264

import (
	mathbits "math/bits"
	"testing"

	"github.com/bluenviron/mediacommon/v2/pkg/bits"
	"github.com/stretchr/testify/require"
)

// limitsSPS builds a baseline SPS with the given log2_max_* values.
func limitsSPS(log2FrameNum uint32, log2POCLsb uint32) []byte {
	buf := make([]byte, 64)
	pos := 0
	bits.WriteBitsUnsafe(buf, &pos, 66, 8) // profile_idc
	bits.WriteBitsUnsafe(buf, &pos, 0, 8)
	bits.WriteBitsUnsafe(buf, &pos, 30, 8) // level_idc
	writeGolomb(buf, &pos, 0)              // seq_parameter_set_id
	writeGolomb(buf, &pos, log2FrameNum)
	writeGolomb(buf, &pos, 0) // pic_order_cnt_type
	writeGolomb(buf, &pos, log2POCLsb)
	writeGolomb(buf, &pos, 1) // max_num_ref_frames
	bits.WriteFlagUnsafe(buf, &pos, false)
	writeGolomb(buf, &pos, 19)            // width
	writeGolomb(buf, &pos, 14)            // height
	bits.WriteFlagUnsafe(buf, &pos, true) // frame_mbs_only_flag
	bits.WriteFlagUnsafe(buf, &pos, true)
	bits.WriteFlagUnsafe(buf, &pos, false) // cropping
	bits.WriteFlagUnsafe(buf, &pos, false) // VUI
	bits.WriteFlagUnsafe(buf, &pos, true)  // stop bit

	// insert emulation prevention bytes
	ret := []byte{0x67}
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
	require.NoError(t, sps.Unmarshal(limitsSPS(12, 12)))
	require.Equal(t, uint32(12), sps.Log2MaxFrameNumMinus4)
	require.Equal(t, uint32(12), sps.Log2MaxPicOrderCntLsbMinus4)

	for _, v := range []uint32{13, 60, 0x7FFFFFFF, 0xFFFFFFF0, 0xFFFFFFFC} {
		require.EqualError(t, sps.Unmarshal(limitsSPS(v, 0)), "invalid log2_max_frame_num_minus4")
		require.EqualError(t, sps.Unmarshal(limitsSPS(0, v)), "invalid log2_max_pic_order_cnt_lsb_minus4")

		d := &DTSExtractor{}
		d.Initialize()
		_, err := d.Extract([][]byte{limitsSPS(0, v), {0x65, 0xe1}}, 0)
		require.Error(t, err)
	}
}

func writeGolomb(buf []byte, pos *int, v uint32) {
	n := mathbits.Len64(uint64(v) + 1)
	bits.WriteBitsUnsafe(buf, pos, 0, n-1)
	bits.WriteBitsUnsafe(buf, pos, uint64(v)+1, n)
}
