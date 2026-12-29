package store

import (
	"bytes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"hash/crc32"
)

// 記録の形式:
//
//	magic(4) | 本体長(4) | 本体CRC(4) | 先頭12バイトのCRC(4) | 本体
//	本体 = seq(8) | 種類(1) | ID長(2) | ID | nonce(12) | 暗号文+タグ
//
// seq・種類・ID は暗号の関連データに含める。
const (
	magic      = "ORJ1"
	headerSize = 16
	nonceSize  = 12
)

type recKind byte

const (
	recJob recKind = iota + 1
	recJobDelete
	recBundle
	recBundleDelete
)

type record struct {
	seq   uint64
	kind  recKind
	id    string
	plain []byte
}

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

func recordAAD(prefix []byte) []byte {
	return append([]byte("orcaport/journal/v1\x00"), prefix...)
}

func encodeRecord(aead cipher.AEAD, r record) []byte {
	body := binary.LittleEndian.AppendUint64(nil, r.seq)
	body = append(body, byte(r.kind))
	body = binary.LittleEndian.AppendUint16(body, uint16(len(r.id)))
	body = append(body, r.id...)
	aad := recordAAD(body)
	var nonce [nonceSize]byte
	rand.Read(nonce[:])
	body = append(body, nonce[:]...)
	body = aead.Seal(body, nonce[:], r.plain, aad)

	out := append(make([]byte, 0, headerSize+len(body)), magic...)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(body)))
	out = binary.LittleEndian.AppendUint32(out, crc32.Checksum(body, castagnoli))
	out = binary.LittleEndian.AppendUint32(out, crc32.Checksum(out, castagnoli))
	return append(out, body...)
}

func decodeBody(aead cipher.AEAD, body []byte) (record, bool) {
	if len(body) < 11 {
		return record{}, false
	}
	n := 11 + int(binary.LittleEndian.Uint16(body[9:]))
	if len(body) < n+nonceSize+aead.Overhead() {
		return record{}, false
	}
	plain, err := aead.Open(nil, body[n:n+nonceSize], body[n+nonceSize:], recordAAD(body[:n]))
	if err != nil {
		return record{}, false
	}
	return record{binary.LittleEndian.Uint64(body), recKind(body[8]), string(body[11:n]), plain}, true
}

type scanResult struct {
	records []record
	damaged int  // 捨てた壊れた区間の数
	torn    bool // 末尾が途中で切れていた
}

// frameAt は data の先頭にある記録の全長を返す。header が壊れていれば ok=false。
func frameAt(data []byte) (size int, ok bool) {
	if len(data) < headerSize || string(data[:4]) != magic ||
		crc32.Checksum(data[:12], castagnoli) != binary.LittleEndian.Uint32(data[12:]) {
		return 0, false
	}
	return headerSize + int(binary.LittleEndian.Uint32(data[4:])), true
}

// scan は壊れた区間を飛ばして、読める記録をすべて返す。
// seq が増えていない記録(古い記録の貼り戻しや並べ替え)は捨てる。
func scan(aead cipher.AEAD, data []byte) scanResult {
	var res scanResult
	var last uint64
	bad := false // 壊れた区間の中
	for len(data) > 0 {
		size, ok := frameAt(data)
		if ok && size > len(data) {
			res.torn = true
			return res
		}
		if ok {
			body := data[headerSize:size]
			if crc32.Checksum(body, castagnoli) == binary.LittleEndian.Uint32(data[8:]) {
				if r, ok := decodeBody(aead, body); ok && r.seq > last {
					last, bad = r.seq, false
					res.records = append(res.records, r)
					data = data[size:]
					continue
				}
			}
			res.damaged++
			bad = false
			data = data[size:]
			continue
		}
		next := bytes.Index(data[1:], []byte(magic))
		if next < 0 {
			if len(data) < headerSize {
				res.torn = true
			} else if !bad {
				res.damaged++
			}
			return res
		}
		if !bad {
			res.damaged++
			bad = true
		}
		data = data[next+1:]
	}
	return res
}
