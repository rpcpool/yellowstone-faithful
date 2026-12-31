package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"testing"

	"github.com/gagliardetto/solana-go"
	"github.com/ipfs/go-cid"
	"github.com/ipld/go-ipld-prime"
	"github.com/ipld/go-ipld-prime/codec/dagcbor"
	"github.com/rpcpool/yellowstone-faithful/gsfa"
	"github.com/rpcpool/yellowstone-faithful/indexes"
	"github.com/rpcpool/yellowstone-faithful/indexmeta"
	"github.com/rpcpool/yellowstone-faithful/ipld/ipldbindcode"
	"github.com/sourcegraph/jsonrpc2"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

type nopCloserReaderAt struct{ io.ReaderAt }

func (nopCloserReaderAt) Close() error { return nil }

// newGsfaTestEpoch builds an epoch with a real gsfa index and CAR sections that
// holds one transaction of pk for each signature, given from oldest to newest.
func newGsfaTestEpoch(t *testing.T, number uint64, pk solana.PublicKey, sigs []solana.Signature) *Epoch {
	root := cid.MustParse("bafyreigywdbfkql2vnu3vodbmyhlhkfuegnkv5jorcilumi3gf6yo2jncy")
	dir := t.TempDir()
	writer, err := gsfa.NewGsfaWriter(dir, indexmeta.Meta{}, number, root, indexes.NetworkMainnet, t.TempDir())
	require.NoError(t, err)

	// The gsfa reader rejects an index with only a few accounts, so add more.
	keys := solana.PublicKeySlice{pk}
	for i := range 200 {
		keys = append(keys, solana.PublicKey{255, byte(i), 1})
	}

	var car bytes.Buffer
	car.WriteByte(0) // offset 0 is not a valid location
	for i, sig := range sigs {
		slot := number*432000 + uint64(i)
		node, err := ipld.Marshal(dagcbor.Encode, &ipldbindcode.Transaction{
			Kind: 0,
			// compact-u16 signature count, then the signature
			Data:     ipldbindcode.DataFrame{Kind: 6, Data: append([]byte{1}, sig[:]...)},
			Metadata: ipldbindcode.DataFrame{Kind: 6},
			Slot:     int(slot),
		}, ipldbindcode.Prototypes.Transaction.Type())
		require.NoError(t, err)

		offset := car.Len()
		car.Write(binary.AppendUvarint(nil, uint64(root.ByteLen()+len(node))))
		car.Write(root.Bytes())
		car.Write(node)
		require.NoError(t, writer.Push(uint64(offset), uint64(car.Len()-offset), slot, keys, false, true, false))
	}
	require.NoError(t, writer.Close())

	reader, err := gsfa.NewGsfaReader(dir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })

	return &Epoch{
		epoch:           number,
		gsfaReader:      reader,
		remoteCarReader: nopCloserReaderAt{bytes.NewReader(car.Bytes())},
	}
}

func TestGetSignaturesForAddressNewestFirstAcrossEpochs(t *testing.T) {
	pk := solana.PublicKey{1, 2, 3}
	multi := NewMultiEpoch(&Options{GsfaOnlySignatures: true})

	var newestFirst []string
	for number := uint64(0); number < 4; number++ {
		sigs := []solana.Signature{{byte(number + 1), 1}, {byte(number + 1), 2}}
		multi.epochs[number] = newGsfaTestEpoch(t, number, pk, sigs)
		newestFirst = append([]string{sigs[1].String(), sigs[0].String()}, newestFirst...)
	}

	get := func(options string) []string {
		params := json.RawMessage(fmt.Sprintf(`["%s",%s]`, pk, options))
		conn := &requestContext{ctx: &fasthttp.RequestCtx{}}
		rpcErr, err := multi.handleGetSignaturesForAddress(context.Background(), conn, &jsonrpc2.Request{Params: &params})
		require.NoError(t, err)
		require.Nil(t, rpcErr)

		var reply struct {
			Result []struct {
				Signature string `json:"signature"`
			} `json:"result"`
		}
		require.NoError(t, json.Unmarshal(conn.ctx.Response.Body(), &reply))
		var got []string
		for _, item := range reply.Result {
			got = append(got, item.Signature)
		}
		return got
	}

	// The epochs come from a map, so one call can be in order by chance.
	for range 20 {
		require.Equal(t, newestFirst, get(`{}`))
	}

	// A client pages with the last signature of the previous page.
	var paged []string
	page := get(`{"limit":3}`)
	for len(page) > 0 {
		paged = append(paged, page...)
		require.LessOrEqual(t, len(paged), len(newestFirst), "pages repeat signatures")
		page = get(fmt.Sprintf(`{"limit":3,"before":"%s"}`, page[len(page)-1]))
	}
	require.Equal(t, newestFirst, paged)
}
