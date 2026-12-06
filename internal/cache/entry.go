package cache

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"

	"github.com/schmenniooo/proxie/internal/proxy"
)

// entryMagic identifies the bytes we store. A future layout uses a new
// magic; old entries then fail to decode and are treated as a miss.
const entryMagic = "PX1"

// encodeEntry serializes a response. Hop-by-hop headers and X-Proxie-Cache
// are dropped: the cache status is decided when the entry is served, and
// hop-by-hop headers belong to the upstream connection.
func encodeEntry(status int, header http.Header, body []byte) ([]byte, error) {
	h := header.Clone()
	if h == nil {
		h = http.Header{}
	}
	proxy.RemoveHopHeaders(h)
	h.Del(Header)

	var buf bytes.Buffer
	buf.WriteString(entryMagic)
	if err := binary.Write(&buf, binary.BigEndian, uint32(status)); err != nil {
		return nil, err
	}
	names := slices.Sorted(maps.Keys(h))
	if err := binary.Write(&buf, binary.BigEndian, uint32(len(names))); err != nil {
		return nil, err
	}
	for _, name := range names {
		if err := writeString(&buf, name); err != nil {
			return nil, err
		}
		vals := h.Values(name)
		if err := binary.Write(&buf, binary.BigEndian, uint32(len(vals))); err != nil {
			return nil, err
		}
		for _, v := range vals {
			if err := writeString(&buf, v); err != nil {
				return nil, err
			}
		}
	}
	if err := writeString(&buf, string(body)); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// decodeEntry reads an entry written by encodeEntry.
func decodeEntry(b []byte) (*http.Response, error) {
	r := bytes.NewReader(b)
	magic := make([]byte, len(entryMagic))
	if _, err := io.ReadFull(r, magic); err != nil {
		return nil, errors.New("cache entry truncated")
	}
	if string(magic) != entryMagic {
		return nil, errors.New("cache entry has an unknown layout")
	}
	var status uint32
	if err := binary.Read(r, binary.BigEndian, &status); err != nil {
		return nil, errors.New("cache entry truncated")
	}
	var nHeaders uint32
	if err := binary.Read(r, binary.BigEndian, &nHeaders); err != nil {
		return nil, errors.New("cache entry truncated")
	}
	header := http.Header{}
	for range nHeaders {
		name, err := readString(r)
		if err != nil {
			return nil, err
		}
		var nVals uint32
		if err := binary.Read(r, binary.BigEndian, &nVals); err != nil {
			return nil, errors.New("cache entry truncated")
		}
		for range nVals {
			v, err := readString(r)
			if err != nil {
				return nil, err
			}
			header.Add(name, v)
		}
	}
	body, err := readString(r)
	if err != nil {
		return nil, err
	}
	if r.Len() != 0 {
		return nil, errors.New("cache entry has trailing bytes")
	}
	return &http.Response{
		StatusCode:    int(status),
		Header:        header,
		Body:          io.NopCloser(bytes.NewReader([]byte(body))),
		ContentLength: int64(len(body)),
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
	}, nil
}

func writeString(w io.Writer, s string) error {
	if err := binary.Write(w, binary.BigEndian, uint32(len(s))); err != nil {
		return err
	}
	_, err := io.WriteString(w, s)
	return err
}

func readString(r *bytes.Reader) (string, error) {
	var n uint32
	if err := binary.Read(r, binary.BigEndian, &n); err != nil {
		return "", errors.New("cache entry truncated")
	}
	// Reject a length past the buffer before allocating it. A corrupt
	// entry must not make us allocate an arbitrary amount.
	if uint64(n) > uint64(r.Len()) {
		return "", errors.New("cache entry truncated")
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return "", errors.New("cache entry truncated")
	}
	return string(b), nil
}
