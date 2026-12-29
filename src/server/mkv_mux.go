// mkv_mux.go remuxes any supported adaptive video (MP4/fMP4 H.264/VP9/AV1 or
// WebM VP9/AV1) and audio (MP4/fMP4 AAC/Opus or WebM Opus) into a Matroska
// (.mkv) container without transcoding.
package main

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"

	"github.com/at-wat/ebml-go"
	"github.com/at-wat/ebml-go/mkvcore"
	"github.com/at-wat/ebml-go/webm"
)

const (
	maxMP4Samples      = 2_000_000
	mp4FrameSlabBytes  = 4 << 20
	defaultMKVCuesSize = 256 * 1024
)

type mkvColour struct {
	MatrixCoefficients      uint64 `ebml:"MatrixCoefficients,omitempty"`
	Range                   uint64 `ebml:"Range,omitempty"`
	TransferCharacteristics uint64 `ebml:"TransferCharacteristics,omitempty"`
	Primaries               uint64 `ebml:"Primaries,omitempty"`
}

type mkvVideoElement struct {
	PixelWidth  uint64     `ebml:"PixelWidth"`
	PixelHeight uint64     `ebml:"PixelHeight"`
	Colour      *mkvColour `ebml:"Colour,omitempty"`
}

type mkvTrackEntry struct {
	Name            string           `ebml:"Name,omitempty"`
	TrackNumber     uint64           `ebml:"TrackNumber"`
	TrackUID        uint64           `ebml:"TrackUID"`
	CodecID         string           `ebml:"CodecID"`
	CodecPrivate    []byte           `ebml:"CodecPrivate,omitempty"`
	CodecDelay      uint64           `ebml:"CodecDelay,omitempty"`
	SeekPreRoll     uint64           `ebml:"SeekPreRoll,omitempty"`
	TrackType       uint64           `ebml:"TrackType"`
	DefaultDuration uint64           `ebml:"DefaultDuration,omitempty"`
	Audio           *webm.Audio      `ebml:"Audio,omitempty"`
	Video           *mkvVideoElement `ebml:"Video,omitempty"`
}

type mkvTrackReader interface {
	trackEntry() webm.TrackEntry
	colour() *mkvColour
	nextFrame(context.Context) (webMFrame, error)
	minPTSMs() int64
	shiftTimestamps(int64)
	close()
	fatalErr() error
}

type webMMKVTrackAdapter struct {
	entry   webm.TrackEntry
	source  *webMTrackSource
	shiftMs int64
}

func (a *webMMKVTrackAdapter) trackEntry() webm.TrackEntry { return a.entry }
func (a *webMMKVTrackAdapter) colour() *mkvColour          { return nil }
func (a *webMMKVTrackAdapter) minPTSMs() int64             { return 0 }
func (a *webMMKVTrackAdapter) shiftTimestamps(delta int64) { a.shiftMs += delta }
func (a *webMMKVTrackAdapter) nextFrame(ctx context.Context) (webMFrame, error) {
	frame, err := nextWebMFrame(ctx, a.source)
	if err == nil && !frame.eof && a.shiftMs != 0 {
		frame.timestamp += a.shiftMs
		frame.dts += a.shiftMs
	}
	return frame, err
}
func (a *webMMKVTrackAdapter) close()          { a.source.close() }
func (a *webMMKVTrackAdapter) fatalErr() error { return a.source.fatal.get() }

type mp4SampleMeta struct {
	offset   int64
	size     int64
	dtsMs    int64
	ptsMs    int64
	keyframe bool
}

type mp4TrackSampleSource struct {
	file    *os.File
	rs      *bufferedReadSeeker
	entry   webm.TrackEntry
	col     *mkvColour
	samples []mp4SampleMeta
	minPTS  int64
	shiftMs int64
	index   int
	slab    []byte
	slabOff int
}

func (s *mp4TrackSampleSource) trackEntry() webm.TrackEntry { return s.entry }
func (s *mp4TrackSampleSource) colour() *mkvColour          { return s.col }
func (s *mp4TrackSampleSource) minPTSMs() int64             { return s.minPTS }
func (s *mp4TrackSampleSource) shiftTimestamps(delta int64) { s.shiftMs += delta }
func (s *mp4TrackSampleSource) fatalErr() error             { return nil }
func (s *mp4TrackSampleSource) close() {
	if s != nil && s.file != nil {
		_ = s.file.Close()
	}
}

func (s *mp4TrackSampleSource) allocFrame(size int) []byte {
	if size >= mp4FrameSlabBytes/2 {
		return make([]byte, size)
	}
	if len(s.slab)-s.slabOff < size {
		s.slab = make([]byte, mp4FrameSlabBytes)
		s.slabOff = 0
	}
	buf := s.slab[s.slabOff : s.slabOff+size : s.slabOff+size]
	s.slabOff += size
	return buf
}

func (s *mp4TrackSampleSource) nextFrame(ctx context.Context) (webMFrame, error) {
	if err := ctx.Err(); err != nil {
		return webMFrame{}, err
	}
	if s.index >= len(s.samples) {
		return webMFrame{eof: true}, nil
	}
	sample := s.samples[s.index]
	s.index++
	if sample.size <= 0 || sample.size > 64<<20 {
		return webMFrame{}, errMux
	}
	data := s.allocFrame(int(sample.size))
	if s.rs != nil {
		if s.rs.pos != sample.offset {
			if _, err := s.rs.Seek(sample.offset, io.SeekStart); err != nil {
				return webMFrame{}, err
			}
		}
		if _, err := io.ReadFull(s.rs, data); err != nil {
			return webMFrame{}, err
		}
	} else if _, err := s.file.ReadAt(data, sample.offset); err != nil {
		return webMFrame{}, err
	}
	ts := sample.ptsMs + s.shiftMs
	if ts < 0 {
		ts = 0
	}
	dts := sample.dtsMs + s.shiftMs
	if dts < 0 {
		dts = 0
	}
	return webMFrame{data: data, keyframe: sample.keyframe, timestamp: ts, dts: dts}, nil
}

type mp4TrexDefaults struct {
	duration uint32
	size     uint32
	flags    uint32
}

type mp4STTS struct {
	count uint32
	delta uint32
}

type mp4CTTS struct {
	count  uint32
	offset int64
}

type mp4STSC struct {
	firstChunk      uint32
	samplesPerChunk uint32
}

func iterISOChildBoxes(payload []byte, fn func(kind string, body []byte) error) error {
	for offset := 0; offset < len(payload); {
		header, err := decodeISOBoxHeader(payload[offset:])
		if err != nil {
			return err
		}
		body := payload[offset+header.headerBytes : offset+int(header.size)]
		if err := fn(header.kind, body); err != nil {
			return err
		}
		offset += int(header.size)
	}
	return nil
}

func parseESDSAudioSpecificConfig(esdsBody []byte) []byte {
	// FullBox (4 bytes version/flags) followed by MP4 descriptors.
	if len(esdsBody) <= 4 {
		return nil
	}
	data := esdsBody[4:]
	// Walk descriptor tags (0x03 ES_DescrTag -> 0x04 DecoderConfigDescrTag -> 0x05 DecSpecificInfoTag).
	var findTag func([]byte, byte) []byte
	findTag = func(buf []byte, want byte) []byte {
		for i := 0; i < len(buf); {
			tag := buf[i]
			i++
			size := 0
			for j := 0; j < 4 && i < len(buf); j++ {
				b := buf[i]
				i++
				size = (size << 7) | int(b&0x7f)
				if b&0x80 == 0 {
					break
				}
			}
			if size < 0 || i+size > len(buf) {
				return nil
			}
			body := buf[i : i+size]
			i += size
			if tag == want {
				return append([]byte(nil), body...)
			}
			switch tag {
			case 0x03: // ES_DescrTag: 2-byte ES_ID + 1-byte flags + optional fields
				if len(body) < 3 {
					continue
				}
				flags := body[2]
				pos := 3
				if flags&0x80 != 0 {
					pos += 2
				}
				if flags&0x40 != 0 && pos < len(body) {
					pos += 1 + int(body[pos])
				}
				if flags&0x20 != 0 {
					pos += 2
				}
				if pos < len(body) {
					if found := findTag(body[pos:], want); found != nil {
						return found
					}
				}
			case 0x04: // DecoderConfigDescrTag: 13 bytes fixed header then sub-descriptors
				if len(body) > 13 {
					if found := findTag(body[13:], want); found != nil {
						return found
					}
				}
			}
		}
		return nil
	}
	return findTag(data, 0x05)
}

func buildOpusHeadFromDOps(dOps []byte) []byte {
	// ISO/IEC dOps box: version(1), outputChannelCount(1), preSkip(2 BE),
	// inputSampleRate(4 BE), outputGain(2 BE), channelMappingFamily(1), ...
	if len(dOps) < 11 {
		return nil
	}
	head := make([]byte, 0, 19+len(dOps)-11)
	head = append(head, []byte("OpusHead")...)
	head = append(head, 1) // Ogg Opus version
	head = append(head, dOps[1])
	// Pre-skip (little-endian in OpusHead, big-endian in dOps)
	head = append(head, dOps[3], dOps[2])
	// Input sample rate (little-endian in OpusHead, big-endian in dOps)
	head = append(head, dOps[7], dOps[6], dOps[5], dOps[4])
	// Output gain (little-endian in OpusHead, big-endian in dOps)
	head = append(head, dOps[9], dOps[8])
	head = append(head, dOps[10:]...)
	return head
}

// buildVP9CodecPrivateFromVPCC converts an ISO BMFF vpcC FullBox into the
// Matroska V_VP9 CodecPrivate TLV format (feature IDs 1..4).
func buildVP9CodecPrivateFromVPCC(vpcC []byte) []byte {
	if len(vpcC) < 7 {
		return nil
	}
	profile := vpcC[4]
	level := vpcC[5]
	bitDepth := vpcC[6] >> 4
	chroma := (vpcC[6] >> 1) & 0x07
	return []byte{
		1, 1, profile,
		2, 1, level,
		3, 1, bitDepth,
		4, 1, chroma,
	}
}

func parseMP4ColrBox(body []byte) *mkvColour {
	// ISO/IEC 14496-12 colr box: colour_type ('nclx' = 4 bytes) + primaries(2) + transfer(2) + matrix(2) + full_range(1 bit).
	if len(body) < 11 || string(body[:4]) != "nclx" {
		return nil
	}
	primaries := uint64(binary.BigEndian.Uint16(body[4:6]))
	transfer := uint64(binary.BigEndian.Uint16(body[6:8]))
	matrix := uint64(binary.BigEndian.Uint16(body[8:10]))
	// Matroska Range: 1 = broadcast/limited, 2 = full.
	colourRange := uint64(1)
	if body[10]&0x80 != 0 {
		colourRange = 2
	}
	if primaries == 0 && transfer == 0 && matrix == 0 {
		return nil
	}
	return &mkvColour{
		Primaries:               primaries,
		TransferCharacteristics: transfer,
		MatrixCoefficients:      matrix,
		Range:                   colourRange,
	}
}

func parseMP4SampleEntryWithColour(stsdBody []byte, wantTrackType uint64) (webm.TrackEntry, *mkvColour, error) {
	if len(stsdBody) < 8 {
		return webm.TrackEntry{}, nil, errMux
	}
	count := binary.BigEndian.Uint32(stsdBody[4:8])
	if count == 0 {
		return webm.TrackEntry{}, nil, errMux
	}
	entryHeader, err := decodeISOBoxHeader(stsdBody[8:])
	if err != nil {
		return webm.TrackEntry{}, nil, errMux
	}
	entryBody := stsdBody[8+entryHeader.headerBytes : 8+int(entryHeader.size)]
	switch wantTrackType {
	case webMVideoTrackType:
		// VisualSampleEntry fixed fields: 6 reserved + 2 data_ref_idx + 16 + 2 width + 2 height + 4 + 4 + 4 + 2 + 32 + 2 + 2 = 78 bytes.
		if len(entryBody) < 78 {
			return webm.TrackEntry{}, nil, errMux
		}
		width := uint64(binary.BigEndian.Uint16(entryBody[24:26]))
		height := uint64(binary.BigEndian.Uint16(entryBody[26:28]))
		if width == 0 || height == 0 {
			return webm.TrackEntry{}, nil, errMux
		}
		var codecID string
		var codecPrivate []byte
		var col *mkvColour
		_ = iterISOChildBoxes(entryBody[78:], func(kind string, body []byte) error {
			if kind == "colr" && col == nil {
				col = parseMP4ColrBox(body)
			}
			return nil
		})
		switch entryHeader.kind {
		case "av01":
			codecID = "V_AV1"
			_ = iterISOChildBoxes(entryBody[78:], func(kind string, body []byte) error {
				if kind == "av1C" {
					codecPrivate = append([]byte(nil), body...)
				}
				return nil
			})
		case "avc1", "avc3":
			codecID = "V_MPEG4/ISO/AVC"
			_ = iterISOChildBoxes(entryBody[78:], func(kind string, body []byte) error {
				if kind == "avcC" {
					codecPrivate = append([]byte(nil), body...)
				}
				return nil
			})
		case "hvc1", "hev1":
			codecID = "V_MPEGH/ISO/HEVC"
			_ = iterISOChildBoxes(entryBody[78:], func(kind string, body []byte) error {
				if kind == "hvcC" {
					codecPrivate = append([]byte(nil), body...)
				}
				return nil
			})
		case "vp09":
			codecID = "V_VP9"
			_ = iterISOChildBoxes(entryBody[78:], func(kind string, body []byte) error {
				if kind == "vpcC" {
					codecPrivate = buildVP9CodecPrivateFromVPCC(body)
				}
				return nil
			})
		case "vp08":
			codecID = "V_VP8"
		default:
			return webm.TrackEntry{}, nil, errMux
		}
		return webm.TrackEntry{
			TrackType:    webMVideoTrackType,
			CodecID:      codecID,
			CodecPrivate: codecPrivate,
			Video:        &webm.Video{PixelWidth: width, PixelHeight: height},
		}, col, nil
	case webMAudioTrackType:
		// AudioSampleEntry fixed fields: 6 reserved + 2 data_ref_idx + 8 + 2 channelCount + 2 sampleSize + 4 + 4 sampleRate(16.16) = 28 bytes.
		if len(entryBody) < 28 {
			return webm.TrackEntry{}, nil, errMux
		}
		channels := uint64(binary.BigEndian.Uint16(entryBody[16:18]))
		sampleRate := float64(binary.BigEndian.Uint32(entryBody[24:28]) >> 16)
		if channels == 0 {
			channels = 2
		}
		if sampleRate <= 0 {
			sampleRate = 48000
		}
		var codecID string
		var codecPrivate []byte
		switch entryHeader.kind {
		case "mp4a":
			codecID = "A_AAC"
			_ = iterISOChildBoxes(entryBody[28:], func(kind string, body []byte) error {
				if kind == "esds" {
					codecPrivate = parseESDSAudioSpecificConfig(body)
				}
				return nil
			})
		case "Opus":
			codecID = "A_OPUS"
			_ = iterISOChildBoxes(entryBody[28:], func(kind string, body []byte) error {
				if kind == "dOps" {
					codecPrivate = buildOpusHeadFromDOps(body)
				}
				return nil
			})
		case "ec-3":
			codecID = "A_EAC3"
		case "ac-3":
			codecID = "A_AC3"
		default:
			return webm.TrackEntry{}, nil, errMux
		}
		return webm.TrackEntry{
			TrackType:    webMAudioTrackType,
			CodecID:      codecID,
			CodecPrivate: codecPrivate,
			Audio:        &webm.Audio{Channels: channels, SamplingFrequency: sampleRate},
		}, nil, nil
	default:
		return webm.TrackEntry{}, nil, errMux
	}
}

func openMP4MKVTrackSource(path string, trackType uint64) (*mp4TrackSampleSource, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	fileSize := info.Size()

	var timescale uint32
	var entry webm.TrackEntry
	var entryColour *mkvColour
	var foundTrack bool
	var trakCount int
	var selectedTrackID uint32
	var defaultTrex mp4TrexDefaults
	trexByTrack := make(map[uint32]mp4TrexDefaults)
	var stts []mp4STTS
	var ctts []mp4CTTS
	var stsc []mp4STSC
	var stszDefault uint32
	var stsz []uint32
	var chunkOffsets []int64
	var syncSamples map[uint32]bool
	var samples []mp4SampleMeta

	type topBox struct {
		kind        string
		offset      int64
		headerBytes int
		size        int64
	}
	var boxes []topBox
	for offset := int64(0); offset < fileSize; {
		h, err := readISOBoxHeader(file, offset, fileSize)
		if err != nil {
			_ = file.Close()
			return nil, errMux
		}
		boxes = append(boxes, topBox{kind: h.kind, offset: offset, headerBytes: h.headerBytes, size: int64(h.size)})
		offset += int64(h.size)
	}

	var parseErr error
	for _, b := range boxes {
		if b.kind != "moov" {
			continue
		}
		if b.size > 64<<20 {
			_ = file.Close()
			return nil, errMux
		}
		moovPayload := make([]byte, b.size-int64(b.headerBytes))
		if _, err := file.ReadAt(moovPayload, b.offset+int64(b.headerBytes)); err != nil {
			_ = file.Close()
			return nil, err
		}
		parseErr = iterISOChildBoxes(moovPayload, func(kind string, body []byte) error {
			switch kind {
			case "mvex":
				_ = iterISOChildBoxes(body, func(k string, tb []byte) error {
					if k == "trex" && len(tb) >= 24 {
						trackID := binary.BigEndian.Uint32(tb[4:8])
						d := mp4TrexDefaults{
							duration: binary.BigEndian.Uint32(tb[12:16]),
							size:     binary.BigEndian.Uint32(tb[16:20]),
							flags:    binary.BigEndian.Uint32(tb[20:24]),
						}
						trexByTrack[trackID] = d
						defaultTrex = d
					}
					return nil
				})
			case "trak":
				trakCount++
				if foundTrack {
					return nil
				}
				var candidateTrackID uint32
				var candidateScale uint32
				var candidateEntry webm.TrackEntry
				var candidateColour *mkvColour
				var candidateValid bool
				var cStts []mp4STTS
				var cCtts []mp4CTTS
				var cStsc []mp4STSC
				var cStszDef uint32
				var cStsz []uint32
				var cOffsets []int64
				var cSync map[uint32]bool
				if err := iterISOChildBoxes(body, func(k string, mb []byte) error {
					if k == "tkhd" {
						if len(mb) >= 16 && mb[0] == 0 {
							candidateTrackID = binary.BigEndian.Uint32(mb[12:16])
						} else if len(mb) >= 24 && mb[0] == 1 {
							candidateTrackID = binary.BigEndian.Uint32(mb[20:24])
						}
						return nil
					}
					if k != "mdia" {
						return nil
					}
					return iterISOChildBoxes(mb, func(mk string, mbody []byte) error {
						switch mk {
						case "mdhd":
							if len(mbody) >= 16 && mbody[0] == 0 {
								candidateScale = binary.BigEndian.Uint32(mbody[12:16])
							} else if len(mbody) >= 24 && mbody[0] == 1 {
								candidateScale = binary.BigEndian.Uint32(mbody[20:24])
							}
						case "minf":
							return iterISOChildBoxes(mbody, func(nk string, nbody []byte) error {
								if nk != "stbl" {
									return nil
								}
								return iterISOChildBoxes(nbody, func(sk string, sbody []byte) error {
									switch sk {
									case "stsd":
										if parsed, col, pErr := parseMP4SampleEntryWithColour(sbody, trackType); pErr == nil {
											candidateEntry = parsed
											candidateColour = col
											candidateValid = true
										}
									case "stts":
										if len(sbody) >= 8 {
											cnt := binary.BigEndian.Uint32(sbody[4:8])
											for i := uint32(0); i < cnt && int(8+(i+1)*8) <= len(sbody); i++ {
												cStts = append(cStts, mp4STTS{
													count: binary.BigEndian.Uint32(sbody[8+i*8 : 12+i*8]),
													delta: binary.BigEndian.Uint32(sbody[12+i*8 : 16+i*8]),
												})
											}
										}
									case "ctts":
										if len(sbody) >= 8 {
											version := sbody[0]
											cnt := binary.BigEndian.Uint32(sbody[4:8])
											for i := uint32(0); i < cnt && int(8+(i+1)*8) <= len(sbody); i++ {
												var off int64
												if version == 0 {
													off = int64(binary.BigEndian.Uint32(sbody[12+i*8 : 16+i*8]))
												} else {
													off = int64(int32(binary.BigEndian.Uint32(sbody[12+i*8 : 16+i*8])))
												}
												cCtts = append(cCtts, mp4CTTS{
													count:  binary.BigEndian.Uint32(sbody[8+i*8 : 12+i*8]),
													offset: off,
												})
											}
										}
									case "stsc":
										if len(sbody) >= 8 {
											cnt := binary.BigEndian.Uint32(sbody[4:8])
											for i := uint32(0); i < cnt && int(8+(i+1)*12) <= len(sbody); i++ {
												cStsc = append(cStsc, mp4STSC{
													firstChunk:      binary.BigEndian.Uint32(sbody[8+i*12 : 12+i*12]),
													samplesPerChunk: binary.BigEndian.Uint32(sbody[12+i*12 : 16+i*12]),
												})
											}
										}
									case "stsz":
										if len(sbody) >= 12 {
											cStszDef = binary.BigEndian.Uint32(sbody[4:8])
											cnt := binary.BigEndian.Uint32(sbody[8:12])
											if cnt > maxMP4Samples {
												return errMux
											}
											if cStszDef == 0 {
												cStsz = make([]uint32, 0, cnt)
												for i := uint32(0); i < cnt && int(12+(i+1)*4) <= len(sbody); i++ {
													cStsz = append(cStsz, binary.BigEndian.Uint32(sbody[12+i*4:16+i*4]))
												}
											} else {
												cStsz = make([]uint32, cnt)
												for i := range cStsz {
													cStsz[i] = cStszDef
												}
											}
										}
									case "stco":
										if len(sbody) >= 8 {
											cnt := binary.BigEndian.Uint32(sbody[4:8])
											for i := uint32(0); i < cnt && int(8+(i+1)*4) <= len(sbody); i++ {
												cOffsets = append(cOffsets, int64(binary.BigEndian.Uint32(sbody[8+i*4:12+i*4])))
											}
										}
									case "co64":
										if len(sbody) >= 8 {
											cnt := binary.BigEndian.Uint32(sbody[4:8])
											for i := uint32(0); i < cnt && int(8+(i+1)*8) <= len(sbody); i++ {
												cOffsets = append(cOffsets, int64(binary.BigEndian.Uint64(sbody[8+i*8:16+i*8])))
											}
										}
									case "stss":
										if len(sbody) >= 8 {
											cnt := binary.BigEndian.Uint32(sbody[4:8])
											cSync = make(map[uint32]bool, cnt)
											for i := uint32(0); i < cnt && int(8+(i+1)*4) <= len(sbody); i++ {
												cSync[binary.BigEndian.Uint32(sbody[8+i*4:12+i*4])] = true
											}
										}
									}
									return nil
								})
							})
						}
						return nil
					})
				}); err != nil {
					return err
				}
				if candidateValid && candidateScale > 0 {
					selectedTrackID = candidateTrackID
					timescale = candidateScale
					entry = candidateEntry
					entryColour = candidateColour
					stts, ctts, stsc, stszDefault, stsz, chunkOffsets, syncSamples = cStts, cCtts, cStsc, cStszDef, cStsz, cOffsets, cSync
					foundTrack = true
				}
			}
			return nil
		})
		if parseErr != nil {
			_ = file.Close()
			return nil, parseErr
		}
	}
	if !foundTrack || timescale == 0 {
		_ = file.Close()
		return nil, errMux
	}

	trex := defaultTrex
	if selectedTrackID != 0 {
		if matched, ok := trexByTrack[selectedTrackID]; ok {
			trex = matched
		}
	}

	// Build sample list from classic stbl tables if present.
	if len(stsz) > 0 && len(chunkOffsets) > 0 && len(stsc) > 0 {
		_ = stszDefault
		// Expand DTS from stts and CTO from ctts.
		dts := make([]int64, 0, len(stsz))
		var curDTS int64
		for _, item := range stts {
			for i := uint32(0); i < item.count && len(dts) < len(stsz); i++ {
				dts = append(dts, curDTS)
				curDTS += int64(item.delta)
			}
		}
		cto := make([]int64, 0, len(stsz))
		for _, item := range ctts {
			for i := uint32(0); i < item.count && len(cto) < len(stsz); i++ {
				cto = append(cto, item.offset)
			}
		}
		sampleIdx := 0
		stscIdx := 0
		for chunkIdx := 0; chunkIdx < len(chunkOffsets) && sampleIdx < len(stsz); chunkIdx++ {
			chunkNum := uint32(chunkIdx + 1)
			for stscIdx+1 < len(stsc) && stsc[stscIdx+1].firstChunk <= chunkNum {
				stscIdx++
			}
			spc := stsc[stscIdx].samplesPerChunk
			pos := chunkOffsets[chunkIdx]
			for s := uint32(0); s < spc && sampleIdx < len(stsz); s++ {
				sz := int64(stsz[sampleIdx])
				if pos < 0 || sz <= 0 || pos+sz > fileSize {
					_ = file.Close()
					return nil, errMux
				}
				var sampleDTS int64
				if sampleIdx < len(dts) {
					sampleDTS = dts[sampleIdx]
				}
				samplePTS := sampleDTS
				if sampleIdx < len(cto) {
					samplePTS += cto[sampleIdx]
				}
				keyframe := trackType == webMAudioTrackType || len(syncSamples) == 0 || syncSamples[uint32(sampleIdx+1)]
				samples = append(samples, mp4SampleMeta{
					offset:   pos,
					size:     sz,
					dtsMs:    sampleDTS * 1000 / int64(timescale),
					ptsMs:    samplePTS * 1000 / int64(timescale),
					keyframe: keyframe,
				})
				pos += sz
				sampleIdx++
			}
		}
	}

	// Also parse fragmented MP4 (moof + mdat) segments if present.
	var runningDTS int64
	for boxIdx, b := range boxes {
		if b.kind != "moof" {
			continue
		}
		if b.size > 16<<20 {
			_ = file.Close()
			return nil, errMux
		}
		var mdatPayloadOffset int64
		for nextIdx := boxIdx + 1; nextIdx < len(boxes); nextIdx++ {
			if boxes[nextIdx].kind == "moof" {
				break
			}
			if boxes[nextIdx].kind == "mdat" {
				mdatPayloadOffset = boxes[nextIdx].offset + int64(boxes[nextIdx].headerBytes)
				break
			}
		}
		moofPayload := make([]byte, b.size-int64(b.headerBytes))
		if _, err := file.ReadAt(moofPayload, b.offset+int64(b.headerBytes)); err != nil {
			_ = file.Close()
			return nil, err
		}
		if err := iterISOChildBoxes(moofPayload, func(kind string, body []byte) error {
			if kind != "traf" {
				return nil
			}
			var trafTrackID uint32
			baseOffset := b.offset
			hasBaseOffset := false
			defDuration := trex.duration
			defSize := trex.size
			defFlags := trex.flags
			hasDefFlags := trex.flags != 0
			tfdtSet := false
			var baseTime int64
			type trunInfo struct {
				body []byte
			}
			var truns []trunInfo
			_ = iterISOChildBoxes(body, func(tk string, tbody []byte) error {
				switch tk {
				case "tfhd":
					if len(tbody) < 8 {
						return nil
					}
					trafTrackID = binary.BigEndian.Uint32(tbody[4:8])
					flags := binary.BigEndian.Uint32(tbody[0:4]) & 0x00ffffff
					pos := 8
					if flags&0x000001 != 0 && pos+8 <= len(tbody) {
						baseOffset = int64(binary.BigEndian.Uint64(tbody[pos : pos+8]))
						hasBaseOffset = true
						pos += 8
					}
					if flags&0x000002 != 0 && pos+4 <= len(tbody) {
						pos += 4 // sample_description_index
					}
					if flags&0x000008 != 0 && pos+4 <= len(tbody) {
						defDuration = binary.BigEndian.Uint32(tbody[pos : pos+4])
						pos += 4
					}
					if flags&0x000010 != 0 && pos+4 <= len(tbody) {
						defSize = binary.BigEndian.Uint32(tbody[pos : pos+4])
						pos += 4
					}
					if flags&0x000020 != 0 && pos+4 <= len(tbody) {
						defFlags = binary.BigEndian.Uint32(tbody[pos : pos+4])
						hasDefFlags = true
					}
				case "tfdt":
					if len(tbody) >= 8 && tbody[0] == 0 {
						baseTime = int64(binary.BigEndian.Uint32(tbody[4:8]))
						tfdtSet = true
					} else if len(tbody) >= 12 && tbody[0] == 1 {
						baseTime = int64(binary.BigEndian.Uint64(tbody[4:12]))
						tfdtSet = true
					}
				case "trun":
					truns = append(truns, trunInfo{body: tbody})
				}
				return nil
			})
			if selectedTrackID == 0 {
				// Without a parsed tkhd track ID, fragmented track ownership is
				// only unambiguous when the movie contains a single track.
				if trakCount > 1 {
					return errMux
				}
			} else if trafTrackID == 0 || trafTrackID != selectedTrackID {
				return nil
			}
			if tfdtSet {
				runningDTS = baseTime
			}
			dataPos := baseOffset
			dataPosValid := hasBaseOffset || mdatPayloadOffset > 0
			if !hasBaseOffset && mdatPayloadOffset > 0 {
				dataPos = mdatPayloadOffset
			}
			for trunIdx, tr := range truns {
				tb := tr.body
				if len(tb) < 8 {
					continue
				}
				version := tb[0]
				flags := binary.BigEndian.Uint32(tb[0:4]) & 0x00ffffff
				count := binary.BigEndian.Uint32(tb[4:8])
				if int64(len(samples))+int64(count) > maxMP4Samples {
					return errMux
				}
				pos := 8
				if flags&0x000001 != 0 && pos+4 <= len(tb) {
					dataOffset := int32(binary.BigEndian.Uint32(tb[pos : pos+4]))
					dataPos = baseOffset + int64(dataOffset)
					dataPosValid = true
					pos += 4
				}
				if count > 0 && !dataPosValid {
					return errMux
				}
				var firstFlags uint32
				hasFirstFlags := false
				if flags&0x000004 != 0 && pos+4 <= len(tb) {
					firstFlags = binary.BigEndian.Uint32(tb[pos : pos+4])
					hasFirstFlags = true
					pos += 4
				}
				for i := uint32(0); i < count; i++ {
					dur := defDuration
					sz := defSize
					sf := defFlags
					hasFlags := hasDefFlags
					if i == 0 && hasFirstFlags {
						sf = firstFlags
						hasFlags = true
					}
					var cto int64
					if flags&0x000100 != 0 {
						if pos+4 > len(tb) {
							break
						}
						dur = binary.BigEndian.Uint32(tb[pos : pos+4])
						pos += 4
					}
					if flags&0x000200 != 0 {
						if pos+4 > len(tb) {
							break
						}
						sz = binary.BigEndian.Uint32(tb[pos : pos+4])
						pos += 4
					}
					if flags&0x000400 != 0 {
						if pos+4 > len(tb) {
							break
						}
						sf = binary.BigEndian.Uint32(tb[pos : pos+4])
						hasFlags = true
						pos += 4
					}
					if flags&0x000800 != 0 {
						if pos+4 > len(tb) {
							break
						}
						if version == 0 {
							cto = int64(binary.BigEndian.Uint32(tb[pos : pos+4]))
						} else {
							cto = int64(int32(binary.BigEndian.Uint32(tb[pos : pos+4])))
						}
						pos += 4
					}
					if dataPos < 0 || sz == 0 || dataPos+int64(sz) > fileSize {
						return errMux
					}
					// ISO BMFF sample_is_non_sync_sample is bit 16 (0x00010000).
					// When sample flags are omitted entirely, only mark the first
					// sample of the first trun in a fragment as a keyframe rather
					// than flagging every P/B-frame as a sync sample.
					var keyframe bool
					if trackType == webMAudioTrackType {
						keyframe = true
					} else if hasFlags {
						keyframe = (sf & 0x00010000) == 0
					} else {
						keyframe = trunIdx == 0 && i == 0
					}
					samples = append(samples, mp4SampleMeta{
						offset:   dataPos,
						size:     int64(sz),
						dtsMs:    runningDTS * 1000 / int64(timescale),
						ptsMs:    (runningDTS + cto) * 1000 / int64(timescale),
						keyframe: keyframe,
					})
					dataPos += int64(sz)
					runningDTS += int64(dur)
				}
			}
			return nil
		}); err != nil {
			_ = file.Close()
			return nil, err
		}
	}
	if len(samples) == 0 {
		_ = file.Close()
		return nil, errMux
	}
	// Record minimum PTS without shifting this track alone; muxMKVForDimensions
	// applies a common shift across both video and audio to preserve A/V sync.
	var minPTS int64
	for _, s := range samples {
		if s.ptsMs < minPTS {
			minPTS = s.ptsMs
		}
		if s.dtsMs < minPTS {
			minPTS = s.dtsMs
		}
	}
	return &mp4TrackSampleSource{file: file, rs: newBufferedReadSeeker(file, muxIOBufferSize), entry: entry, col: entryColour, samples: samples, minPTS: minPTS}, nil
}

func openMKVTrack(path, kind string, trackType uint64) (mkvTrackReader, error) {
	if kind == "video/webm" || kind == "audio/webm" {
		entry, err := readWebMTrackEntry(path, trackType)
		if err != nil {
			return nil, err
		}
		source, err := openWebMTrackSource(path, trackType)
		if err != nil {
			return nil, err
		}
		return &webMMKVTrackAdapter{entry: entry, source: source}, nil
	}
	return openMP4MKVTrackSource(path, trackType)
}

func buildMKVTrackDescriptionEntry(track webm.TrackEntry, col *mkvColour) interface{} {
	if col == nil || track.Video == nil {
		return track
	}
	return mkvTrackEntry{
		Name:            track.Name,
		TrackNumber:     track.TrackNumber,
		TrackUID:        track.TrackUID,
		CodecID:         track.CodecID,
		CodecPrivate:    track.CodecPrivate,
		CodecDelay:      track.CodecDelay,
		SeekPreRoll:     track.SeekPreRoll,
		TrackType:       track.TrackType,
		DefaultDuration: track.DefaultDuration,
		Video: &mkvVideoElement{
			PixelWidth:  track.Video.PixelWidth,
			PixelHeight: track.Video.PixelHeight,
			Colour:      col,
		},
	}
}

// muxMKVForDimensions remuxes any supported MP4/fMP4 or WebM video and audio
// tracks into a standard Matroska (.mkv) container with SeekHead and Cues.
func muxMKVForDimensions(ctx context.Context, videoPath, audioPath, outputPath, videoKind, audioKind string, expectedWidth, expectedHeight int) (err error) {
	return muxMKVForDimensionsWithReserve(ctx, videoPath, audioPath, outputPath, videoKind, audioKind, expectedWidth, expectedHeight, defaultMKVCuesSize)
}

func muxMKVForDimensionsWithReserve(ctx context.Context, videoPath, audioPath, outputPath, videoKind, audioKind string, expectedWidth, expectedHeight, cuesReserve int) (err error) {
	if cuesReserve < defaultMKVCuesSize {
		cuesReserve = defaultMKVCuesSize
	}
	videoReader, err := openMKVTrack(videoPath, videoKind, webMVideoTrackType)
	if err != nil {
		return err
	}
	defer videoReader.close()
	audioReader, err := openMKVTrack(audioPath, audioKind, webMAudioTrackType)
	if err != nil {
		return err
	}
	defer audioReader.close()

	// Shift both video and audio by the same positive offset whenever either
	// track has negative composition offsets, keeping A/V sync intact.
	commonMin := min(int64(0), min(videoReader.minPTSMs(), audioReader.minPTSMs()))
	if commonMin < 0 {
		shift := -commonMin
		videoReader.shiftTimestamps(shift)
		audioReader.shiftTimestamps(shift)
	}

	videoTrack := normalizeWebMTrack(videoReader.trackEntry(), 1, webMVideoTrackType)
	audioTrack := normalizeWebMTrack(audioReader.trackEntry(), 2, webMAudioTrackType)
	if videoTrack.Video == nil || videoTrack.Video.PixelWidth == 0 || videoTrack.Video.PixelHeight == 0 || audioTrack.Audio == nil {
		return errMux
	}
	if (expectedWidth > 0 && videoTrack.Video.PixelWidth != uint64(expectedWidth)) ||
		(expectedHeight > 0 && videoTrack.Video.PixelHeight != uint64(expectedHeight)) {
		return errMux
	}

	output, err := os.OpenFile(outputPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	outputClosed := false
	defer func() {
		if !outputClosed {
			if closeErr := output.Close(); closeErr != nil {
				err = errors.Join(err, closeErr)
			}
		}
	}()

	writerFatal := &muxAsyncError{}
	bufferedOut := newBufferedWriteSeeker(output, muxIOBufferSize)
	descriptions := []mkvcore.TrackDescription{
		{TrackNumber: 1, TrackEntry: buildMKVTrackDescriptionEntry(videoTrack, videoReader.colour())},
		{TrackNumber: 2, TrackEntry: audioTrack},
	}
	writers, err := mkvcore.NewSimpleBlockWriter(
		bufferedOut,
		descriptions,
		mkvcore.WithEBMLHeader(webm.EBMLHeader{
			EBMLVersion: 1, EBMLReadVersion: 1, EBMLMaxIDLength: 4, EBMLMaxSizeLength: 8,
			DocType: "matroska", DocTypeVersion: 4, DocTypeReadVersion: 2,
		}),
		mkvcore.WithSeekHead(true),
		mkvcore.WithCues(cuesReserve),
		mkvcore.WithMinMaxClusterDuration(1, 1000, 5000),
		mkvcore.WithOnFatalHandler(writerFatal.set),
	)
	if err != nil {
		return err
	}
	writePump := muxWritePumpFrom(writerFatal, writers)
	writersClosed := false
	closeWriters := func() error { return writePump.close() }
	defer func() {
		if !writersClosed {
			_ = closeWriters()
		}
	}()

	videoFrame, err := videoReader.nextFrame(ctx)
	if err != nil {
		return err
	}
	audioFrame, err := audioReader.nextFrame(ctx)
	if err != nil {
		return err
	}
	var wroteVideo, wroteAudio bool
	for !videoFrame.eof || !audioFrame.eof {
		if err := ctx.Err(); err != nil {
			return err
		}
		if fatal := writerFatal.get(); fatal != nil {
			return fatal
		}
		// Interleave by monotonic decode timestamp (tie-breaking on PTS) so
		// MP4 tracks with B-frame composition offsets stay synchronized with
		// audio across cluster boundaries and keep initial tc0 anchored at the
		// earliest presentation time.
		writeVideo := audioFrame.eof || (!videoFrame.eof && (videoFrame.dts < audioFrame.dts || (videoFrame.dts == audioFrame.dts && videoFrame.timestamp <= audioFrame.timestamp)))
		if writeVideo {
			if err := writePump.write(ctx, 0, videoFrame.keyframe, videoFrame.timestamp, videoFrame.data); err != nil {
				return err
			}
			wroteVideo = true
			videoFrame, err = videoReader.nextFrame(ctx)
		} else {
			if err := writePump.write(ctx, 1, audioFrame.keyframe, audioFrame.timestamp, audioFrame.data); err != nil {
				return err
			}
			wroteAudio = true
			audioFrame, err = audioReader.nextFrame(ctx)
		}
		if err != nil {
			return err
		}
	}
	if !wroteVideo || !wroteAudio {
		return errMux
	}
	if err := closeWriters(); err != nil {
		return err
	}
	writersClosed = true
	if fatal := writerFatal.get(); fatal != nil {
		return fatal
	}
	if fatal := videoReader.fatalErr(); fatal != nil {
		return fatal
	}
	if fatal := audioReader.fatalErr(); fatal != nil {
		return fatal
	}
	if err := bufferedOut.Flush(); err != nil {
		return err
	}
	if err := output.Sync(); err != nil {
		return err
	}
	if err := output.Close(); err != nil {
		outputClosed = true
		return err
	}
	outputClosed = true
	return nil
}

// Verify ebml import is used cleanly when inspecting MKV headers.
func readMKVDocType(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	var header struct {
		Header webm.EBMLHeader `ebml:"EBML,stop"`
	}
	err = ebml.Unmarshal(file, &header, ebml.WithMaxLeafElementSize(1<<20))
	if err != nil && !errors.Is(err, ebml.ErrReadStopped) {
		return "", err
	}
	return header.Header.DocType, nil
}
