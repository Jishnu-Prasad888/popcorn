package stream

import (
	"encoding/binary"
	"errors"
	"io"
)

// Just enough of ISO BMFF to cut ffmpeg's fragmented MP4 into HLS segments:
// which track is the video, its timescale, and when each fragment starts.

var errBadMP4 = errors.New("unexpected MP4 data from ffmpeg")

// maxHeaderBox bounds the boxes that are read into memory (moov, moof).
const maxHeaderBox = 16 << 20

// boxHeader reads the next top-level box header. header is returned as read, so
// that the box can be copied through; body is the number of bytes that follow.
func boxHeader(r io.Reader) (typ string, header []byte, body int64, err error) {
	header = make([]byte, 8, 16)
	if _, err = io.ReadFull(r, header); err != nil {
		return "", nil, 0, err
	}
	size := int64(binary.BigEndian.Uint32(header))
	typ = string(header[4:8])
	if size == 1 {
		header = header[:16]
		if _, err = io.ReadFull(r, header[8:]); err != nil {
			return "", nil, 0, err
		}
		size = int64(binary.BigEndian.Uint64(header[8:]))
	}
	body = size - int64(len(header))
	if body < 0 {
		return "", nil, 0, errBadMP4
	}
	return typ, header, body, nil
}

// children calls f for each box directly inside b.
func children(b []byte, f func(typ string, body []byte)) {
	for len(b) >= 8 {
		size := int(binary.BigEndian.Uint32(b))
		if size < 8 || size > len(b) {
			return
		}
		f(string(b[4:8]), b[8:size])
		b = b[size:]
	}
}

type mp4Track struct {
	id        uint32
	timescale uint32
	duration  uint32 // default sample duration (trex)
	// delay is how long after the start of the stream, in seconds, the
	// track's first sample is shown (an empty edit): audio can begin before
	// the first keyframe of the picture.
	delay float64
}

// timedTrack picks the track that segments are measured by: the video, else the
// first one.
func timedTrack(moov []byte) (mp4Track, error) {
	var first, video mp4Track
	var movieScale uint32
	defaults := map[uint32]uint32{}
	children(moov, func(typ string, body []byte) {
		switch typ {
		case "mvhd":
			movieScale = versioned32(body, 8, 16)
		case "trak":
			var t mp4Track
			isVideo := false
			children(body, func(typ string, body []byte) {
				switch typ {
				case "tkhd":
					t.id = versioned32(body, 8, 16)
				case "edts":
					children(body, func(typ string, body []byte) {
						if typ == "elst" {
							t.delay = float64(emptyEdits(body))
						}
					})
				case "mdia":
					children(body, func(typ string, body []byte) {
						switch typ {
						case "mdhd":
							t.timescale = versioned32(body, 8, 16)
						case "hdlr":
							isVideo = len(body) >= 12 && string(body[8:12]) == "vide"
						}
					})
				}
			})
			if first.id == 0 {
				first = t
			}
			if isVideo && video.id == 0 {
				video = t
			}
		case "mvex":
			children(body, func(typ string, body []byte) {
				if typ == "trex" && len(body) >= 16 {
					defaults[binary.BigEndian.Uint32(body[4:])] = binary.BigEndian.Uint32(body[12:])
				}
			})
		}
	})
	if video.id == 0 {
		video = first
	}
	if video.id == 0 || video.timescale == 0 {
		return video, errBadMP4
	}
	video.duration = defaults[video.id]
	if movieScale > 0 {
		video.delay /= float64(movieScale)
	}
	return video, nil
}

// emptyEdits sums the durations, in the movie's timescale, of the edits of an
// elst box that show nothing.
func emptyEdits(b []byte) (total uint64) {
	if len(b) < 8 {
		return 0
	}
	entry := 12
	if b[0] == 1 {
		entry = 20
	}
	for at, n := 8, int(binary.BigEndian.Uint32(b[4:])); n > 0 && at+entry <= len(b); n, at = n-1, at+entry {
		if b[0] == 1 {
			if int64(binary.BigEndian.Uint64(b[at+8:])) == -1 {
				total += binary.BigEndian.Uint64(b[at:])
			}
		} else if int32(binary.BigEndian.Uint32(b[at+4:])) == -1 {
			total += uint64(binary.BigEndian.Uint32(b[at:]))
		}
	}
	return total
}

// versioned32 reads a 32-bit field of a full box whose offset (after version
// and flags being at 0) depends on the version.
func versioned32(b []byte, v0, v1 int) uint32 {
	at := v0 + 4
	if len(b) > 0 && b[0] == 1 {
		at = v1 + 4
	}
	if len(b) < at+4 {
		return 0
	}
	return binary.BigEndian.Uint32(b[at:])
}

// fragmentTimes returns when a moof's samples of the track start and end, in
// the track's timescale. ok is false if the fragment has none.
func fragmentTimes(moof []byte, tr mp4Track) (start, end uint64, ok bool) {
	children(moof, func(typ string, body []byte) {
		if typ != "traf" {
			return
		}
		mine := false
		def := tr.duration
		var base, total uint64
		children(body, func(typ string, b []byte) {
			if len(b) < 8 {
				return
			}
			flags := binary.BigEndian.Uint32(b) & 0xffffff
			switch typ {
			case "tfhd":
				mine = binary.BigEndian.Uint32(b[4:]) == tr.id
				at := 8
				if flags&0x01 != 0 { // base data offset
					at += 8
				}
				if flags&0x02 != 0 { // sample description index
					at += 4
				}
				if flags&0x08 != 0 && len(b) >= at+4 {
					def = binary.BigEndian.Uint32(b[at:])
				}
			case "tfdt":
				if b[0] == 1 && len(b) >= 12 {
					base = binary.BigEndian.Uint64(b[4:])
				} else {
					base = uint64(binary.BigEndian.Uint32(b[4:]))
				}
			case "trun":
				n := int(binary.BigEndian.Uint32(b[4:]))
				if flags&0x100 == 0 {
					total += uint64(n) * uint64(def)
					return
				}
				at, stride := 8, 4
				if flags&0x001 != 0 { // data offset
					at += 4
				}
				if flags&0x004 != 0 { // first sample flags
					at += 4
				}
				for _, f := range []uint32{0x200, 0x400, 0x800} {
					if flags&f != 0 {
						stride += 4
					}
				}
				for i := 0; i < n && at+4 <= len(b); i, at = i+1, at+stride {
					total += uint64(binary.BigEndian.Uint32(b[at:]))
				}
			}
		})
		if mine {
			start, end, ok = base, base+total, true
		}
	})
	return start, end, ok
}
