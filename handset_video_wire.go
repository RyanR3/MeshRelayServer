// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Handset video access, the packets (docs/HANDSET_VIDEO.md; what they do is
// in handset_video.go):
//
//	HANDSET_VIDEO       (0x4F, server -> phone): u8 version | u8 op | u32 access | body
//	HANDSET_VIDEO_REPLY (0x50, phone -> server): u8 version | u8 op | u32 access | body
//
// Big-endian; a string is u16 length + UTF-8. Both travel only inside a
// phone's secure session. access is the number of one access request, and of
// the access once the user says yes.

import (
	"encoding/binary"
	"errors"
	"regexp"
	"unicode/utf8"
)

const (
	PacketTypeHandsetVideo      byte = 0x4F // server -> phone
	PacketTypeHandsetVideoReply byte = 0x50 // phone -> server

	handsetVideoVersion   byte = 1
	handsetVideoMaxPacket      = 1100 // like the other paged packets
	handsetVideoMaxPages       = 32   // one bit each in LIST's want
	handsetVideoIDMax          = 32
	handsetVideoNameMax        = 120 // bytes of a file name
	handsetVideoAllPages       = 0xFFFFFFFF

	// Server -> phone.
	hvOpAsk    byte = 1 // show the question
	hvOpState  byte = 2 // the access is open, or over
	hvOpList   byte = 3 // send the list of recordings
	hvOpFetch  byte = 4 // upload one recording
	hvOpCancel byte = 5 // stop that upload

	// Phone -> server.
	hvOpAnswer byte = 1
	hvOpFiles  byte = 2 // one page of the list
	hvOpUpload byte = 3 // what became of a FETCH
	hvOpEnd    byte = 4 // the user ended the access
	hvOpCheck  byte = 5 // is this access still open?

	hvAnswerShown byte = 0 // the question is on the screen
	hvAnswerYes   byte = 1
	hvAnswerNo    byte = 2
	hvAnswerBusy  byte = 3

	hvStateOver byte = 0
	hvStateOpen byte = 1

	// Why an access is over.
	hvOverUnknown  byte = 0 // not known here (any more): the server restarted, or it is long over
	hvOverAdmin    byte = 1 // an admin withdrew the question or ended the access
	hvOverTime     byte = 2 // nobody answered in time, or the access ran out
	hvOverUser     byte = 3 // the user said no, or ended it
	hvOverHandset  byte = 4 // the handset is busy, was away too long, moved, or changed hands
	hvFilesCut     byte = 1 // FILES flag: there are older recordings than listed
	hvUploadStarts byte = 1
	hvUploadFailed byte = 2

	// Why an upload failed, as the phone says it.
	hvFailOther       byte = 0
	hvFailGone        byte = 1 // the recording is not on the handset any more
	hvFailConnect     byte = 2 // could not connect
	hvFailCertificate byte = 3 // the server's certificate was not accepted
	hvFailRefused     byte = 4 // the server answered with an error
	hvFailBroken      byte = 5 // the connection broke off
	hvFailStopped     byte = 6 // the user stopped it
	hvFailRead        byte = 7 // the recording could not be read
)

// handsetVideoIDRe: the ids a phone gives its recordings.
var handsetVideoIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)

// HandsetVideoFile is one recording as the handset lists it. Name is only
// ever shown and used (sanitised) as a download's file name.
type HandsetVideoFile struct {
	ID       string
	Name     string
	Start    uint64 // UTC, ms since 1970; 0 unknown
	Duration uint32 // seconds; 0 unknown
	Size     uint64
}

// HandsetVideoReply is a parsed 0x50. Only the fields of its Op are set. A
// packet of another version has only Version.
type HandsetVideoReply struct {
	Version byte
	Op      byte
	Access  uint32

	Answer byte // ANSWER

	List      uint32 // FILES
	Page      int
	Pages     int
	Total     int
	FileFlags byte
	Files     []HandsetVideoFile

	Order  uint32 // UPLOAD
	Status byte
	Reason byte
}

// hvReader reads big-endian fields; bad is set once one is missing.
type hvReader struct {
	b   []byte
	bad bool
}

func (r *hvReader) take(n int) []byte {
	if r.bad || len(r.b) < n {
		r.bad = true
		return make([]byte, 8)
	}
	out := r.b[:n]
	r.b = r.b[n:]
	return out
}
func (r *hvReader) u8() byte    { return r.take(1)[0] }
func (r *hvReader) u16() uint16 { return binary.BigEndian.Uint16(r.take(2)) }
func (r *hvReader) u32() uint32 { return binary.BigEndian.Uint32(r.take(4)) }
func (r *hvReader) u64() uint64 { return binary.BigEndian.Uint64(r.take(8)) }

// str reads a string of at most max bytes.
func (r *hvReader) str(max int) string {
	n := int(r.u16())
	if r.bad || n > max || n > len(r.b) || !utf8.Valid(r.b[:n]) {
		r.bad = true
		return ""
	}
	return string(r.take(n))
}

var errHandsetVideo = errors.New("malformed handset video packet")

// ParseHandsetVideoReply parses the body after the type byte. Bytes after
// the last field are ignored.
func ParseHandsetVideoReply(data []byte) (*HandsetVideoReply, error) {
	r := &hvReader{b: data}
	p := &HandsetVideoReply{Version: r.u8()}
	if r.bad {
		return nil, errHandsetVideo
	}
	if p.Version != handsetVideoVersion {
		return p, nil
	}
	p.Op, p.Access = r.u8(), r.u32()
	switch p.Op {
	case hvOpAnswer:
		p.Answer = r.u8()
	case hvOpFiles:
		p.List = r.u32()
		p.Page, p.Pages, p.Total = int(r.u8()), int(r.u8()), int(r.u16())
		p.FileFlags = r.u8()
		n := int(r.u8())
		if !r.bad && (p.Pages < 1 || p.Pages > handsetVideoMaxPages || p.Page >= p.Pages) {
			return nil, errHandsetVideo
		}
		for i := 0; i < n && !r.bad; i++ {
			f := HandsetVideoFile{ID: r.str(handsetVideoIDMax), Name: r.str(handsetVideoNameMax),
				Start: r.u64(), Duration: r.u32(), Size: r.u64()}
			if r.bad || !handsetVideoIDRe.MatchString(f.ID) {
				return nil, errHandsetVideo
			}
			p.Files = append(p.Files, f)
		}
	case hvOpUpload:
		p.Order, p.Status, p.Reason = r.u32(), r.u8(), r.u8()
	}
	if r.bad {
		return nil, errHandsetVideo
	}
	return p, nil
}

func hvHead(typ, op byte, access uint32) []byte {
	return binary.BigEndian.AppendUint32([]byte{typ, handsetVideoVersion, op}, access)
}

// SerializeHandsetVideoReply builds a 0x50 (the phone's side; tests).
func SerializeHandsetVideoReply(p *HandsetVideoReply) []byte {
	b := hvHead(PacketTypeHandsetVideoReply, p.Op, p.Access)
	switch p.Op {
	case hvOpAnswer:
		b = append(b, p.Answer)
	case hvOpFiles:
		b = binary.BigEndian.AppendUint32(b, p.List)
		b = append(b, byte(p.Page), byte(p.Pages))
		b = binary.BigEndian.AppendUint16(b, uint16(p.Total))
		b = append(b, p.FileFlags, byte(len(p.Files)))
		for _, f := range p.Files {
			b = appendRosterName(appendRosterName(b, f.ID), f.Name)
			b = binary.BigEndian.AppendUint64(b, f.Start)
			b = binary.BigEndian.AppendUint32(b, f.Duration)
			b = binary.BigEndian.AppendUint64(b, f.Size)
		}
	case hvOpUpload:
		b = binary.BigEndian.AppendUint32(b, p.Order)
		b = append(b, p.Status, p.Reason)
	}
	return b
}

// buildHandsetVideoAsk: who (of agency) asks; the question stands for
// answerS more seconds, and a yes opens the access for grantMin minutes.
func buildHandsetVideoAsk(access uint32, answerS, grantMin int, who, agency string) []byte {
	b := hvHead(PacketTypeHandsetVideo, hvOpAsk, access)
	b = binary.BigEndian.AppendUint16(b, uint16(answerS))
	b = binary.BigEndian.AppendUint16(b, uint16(grantMin))
	return appendRosterName(appendRosterName(b, who), agency)
}

func buildHandsetVideoState(access uint32, state, reason byte, secondsLeft int) []byte {
	b := append(hvHead(PacketTypeHandsetVideo, hvOpState, access), state, reason)
	return binary.BigEndian.AppendUint32(b, uint32(secondsLeft))
}

// buildHandsetVideoList asks for the pages in want (bit n = page n).
func buildHandsetVideoList(access, list, want uint32) []byte {
	b := binary.BigEndian.AppendUint32(hvHead(PacketTypeHandsetVideo, hvOpList, access), list)
	return binary.BigEndian.AppendUint32(b, want)
}

// buildHandsetVideoFetch: upload recording id to url with token. pin is the
// SHA-256 of the public key of the server's own certificate, or empty.
func buildHandsetVideoFetch(access, order uint32, id string, size uint64, startS int, pin []byte, url, token string) []byte {
	b := binary.BigEndian.AppendUint32(hvHead(PacketTypeHandsetVideo, hvOpFetch, access), order)
	b = appendRosterName(b, id)
	b = binary.BigEndian.AppendUint64(b, size)
	b = binary.BigEndian.AppendUint16(b, uint16(startS))
	b = append(append(b, byte(len(pin))), pin...)
	return appendRosterName(appendRosterName(b, url), token)
}

func buildHandsetVideoCancel(access, order uint32) []byte {
	return binary.BigEndian.AppendUint32(hvHead(PacketTypeHandsetVideo, hvOpCancel, access), order)
}

// HandsetVideo is a parsed 0x4F (the phone's side; tests).
type HandsetVideo struct {
	Version, Op byte
	Access      uint32

	AnswerS, GrantMin int // ASK
	Who, Agency       string

	State, Reason byte // STATE
	SecondsLeft   uint32

	List, Want uint32 // LIST

	Order      uint32 // FETCH, CANCEL
	ID         string // FETCH, as everything below
	Size       uint64
	StartS     int
	Pin        []byte
	URL, Token string
}

// ParseHandsetVideo parses a whole 0x4F the way a handset does (tests).
func ParseHandsetVideo(data []byte) (*HandsetVideo, error) {
	r := &hvReader{b: data}
	if r.u8() != PacketTypeHandsetVideo {
		return nil, errHandsetVideo
	}
	p := &HandsetVideo{Version: r.u8()}
	if r.bad || p.Version != handsetVideoVersion {
		return nil, errHandsetVideo
	}
	p.Op, p.Access = r.u8(), r.u32()
	switch p.Op {
	case hvOpAsk:
		p.AnswerS, p.GrantMin = int(r.u16()), int(r.u16())
		p.Who, p.Agency = r.str(512), r.str(512)
	case hvOpState:
		p.State, p.Reason, p.SecondsLeft = r.u8(), r.u8(), r.u32()
	case hvOpList:
		p.List, p.Want = r.u32(), r.u32()
	case hvOpFetch:
		p.Order, p.ID, p.Size, p.StartS = r.u32(), r.str(handsetVideoIDMax), r.u64(), int(r.u16())
		if n := int(r.u8()); n == 32 {
			p.Pin = append([]byte(nil), r.take(32)...)
		} else if n != 0 {
			r.bad = true
		}
		p.URL, p.Token = r.str(512), r.str(128)
	case hvOpCancel:
		p.Order = r.u32()
	default:
		return nil, errHandsetVideo
	}
	if r.bad {
		return nil, errHandsetVideo
	}
	return p, nil
}
