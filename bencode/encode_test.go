package bencode

import (
	"bytes"
	"fmt"
	"math/big"
	"testing"

	qt "github.com/go-quicktest/qt"
)

type random_encode_test struct {
	value    interface{}
	expected string
}

type random_struct struct {
	ABC         int    `bencode:"abc"`
	SkipThisOne string `bencode:"-"`
	CDE         string
}

type dummy struct {
	a, b, c int
}

func (d *dummy) MarshalBencode() ([]byte, error) {
	var b bytes.Buffer
	_, err := fmt.Fprintf(&b, "i%dei%dei%de", d.a+1, d.b+1, d.c+1)
	if err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

var random_encode_tests = []random_encode_test{
	{int(10), "i10e"},
	{uint(10), "i10e"},
	{"hello, world", "12:hello, world"},
	{true, "i1e"},
	{false, "i0e"},
	{int8(-8), "i-8e"},
	{int16(-16), "i-16e"},
	{int32(32), "i32e"},
	{int64(-64), "i-64e"},
	{uint8(8), "i8e"},
	{uint16(16), "i16e"},
	{uint32(32), "i32e"},
	{uint64(64), "i64e"},
	{random_struct{123, "nono", "hello"}, "d3:CDE5:hello3:abci123ee"},
	{map[string]string{"a": "b", "c": "d"}, "d1:a1:b1:c1:de"},
	{[]byte{1, 2, 3, 4}, "4:\x01\x02\x03\x04"},
	{&[4]byte{1, 2, 3, 4}, "4:\x01\x02\x03\x04"},
	{nil, ""},
	{[]byte{}, "0:"},
	{[]byte(nil), "0:"},
	{"", "0:"},
	{[]int{}, "le"},
	{map[string]int{}, "de"},
	{&dummy{1, 2, 3}, "i2ei3ei4e"},
	{struct {
		A *string
	}{nil}, "d1:A0:e"},
	{struct {
		A *string
	}{new(string)}, "d1:A0:e"},
	{struct {
		A *string `bencode:",omitempty"`
	}{nil}, "de"},
	{struct {
		A *string `bencode:",omitempty"`
	}{new(string)}, "d1:A0:e"},
	// omitempty omits zero values only: empty but non-nil slices and maps are still encoded.
	{struct {
		A []byte         `bencode:",omitempty"`
		B []int          `bencode:",omitempty"`
		C map[string]int `bencode:",omitempty"`
		D []int          `bencode:",omitempty"`
		F int            `bencode:",omitempty"`
		G string         `bencode:",omitempty"`
		H interface{}    `bencode:",omitempty"`
	}{A: []byte{}, B: nil, C: map[string]int{}}, "d1:A0:1:Cdee"},
	// Zero structs with unexported fields are omitted, and non-zero ones aren't, even when only an
	// unexported field is set.
	{struct {
		A omitEmptyUnexported `bencode:",omitempty"`
	}{}, "de"},
	{struct {
		A omitEmptyUnexported `bencode:",omitempty"`
	}{omitEmptyUnexported{B: 1}}, "d1:Ad1:Bi1eee"},
	{struct {
		A omitEmptyUnexported `bencode:",omitempty"`
	}{omitEmptyUnexported{c: 1}}, "d1:Ad1:Bi0eee"},
	{bigIntFromString("62208002200000000000"), "i62208002200000000000e"},
	{*bigIntFromString("62208002200000000000"), "i62208002200000000000e"},
}

type omitEmptyUnexported struct {
	B int
	c int
}

func bigIntFromString(s string) *big.Int {
	bi, ok := new(big.Int).SetString(s, 10)
	if !ok {
		panic(s)
	}
	return bi
}

func TestMarshalEmbeddedNonStruct(t *testing.T) {
	type Count int
	var b []byte
	var err error
	qt.Assert(t, qt.Not(qt.PanicMatches(func() { b, err = Marshal(struct{ Count }{1}) }, ".*")))
	qt.Check(t, qt.IsNil(err))
	qt.Check(t, qt.Equals(string(b), "d5:Counti1ee"))
}

func TestRandomEncode(t *testing.T) {
	for _, test := range random_encode_tests {
		data, err := Marshal(test.value)
		qt.Check(t, qt.IsNil(err), qt.Commentf("%s", test))
		qt.Check(t, qt.Equals(string(data), test.expected))
	}
}
