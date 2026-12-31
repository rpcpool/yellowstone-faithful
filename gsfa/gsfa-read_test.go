package gsfa

import (
	"context"
	"testing"

	"github.com/gagliardetto/solana-go"
	"github.com/ipfs/go-cid"
	"github.com/rpcpool/yellowstone-faithful/gsfa/linkedlog"
	"github.com/rpcpool/yellowstone-faithful/indexes"
	"github.com/rpcpool/yellowstone-faithful/indexmeta"
	"github.com/rpcpool/yellowstone-faithful/ipld/ipldbindcode"
	"github.com/stretchr/testify/require"
)

// The expected results follow the getSignaturesForAddress RPC of Solana, where
// before and until are both exclusive.
func TestGetBeforeUntilIsExclusive(t *testing.T) {
	rootCid := cid.MustParse("bafyreigywdbfkql2vnu3vodbmyhlhkfuegnkv5jorcilumi3gf6yo2jncy")

	// The gsfa reader rejects an index with only a few accounts, so add more.
	pk := solana.PublicKey{1, 2, 3}
	keys := solana.PublicKeySlice{pk}
	for i := range 200 {
		keys = append(keys, solana.PublicKey{255, byte(i), 1})
	}

	// sigs[0] is the newest. Epoch 1 holds sigs[0:3], epoch 0 holds sigs[3:6].
	var sigs [6]solana.Signature
	for i := range sigs {
		sigs[i][0] = byte(i + 1)
	}
	open := func(epoch uint64, first int) *GsfaReader {
		dir := t.TempDir()
		writer, err := NewGsfaWriter(dir, indexmeta.Meta{}, epoch, rootCid, indexes.NetworkMainnet, t.TempDir())
		require.NoError(t, err)
		// Oldest first. The offset is the index of the signature plus one.
		for i := first + 2; i >= first; i-- {
			require.NoError(t, writer.Push(uint64(i+1), 1, 1, keys, false, true, false))
		}
		require.NoError(t, writer.Close())
		reader, err := NewGsfaReader(dir)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, reader.Close()) })
		reader.SetEpoch(epoch)
		return reader
	}
	newer, older := open(1, 0), open(0, 3)
	multi, err := NewGsfaReaderMultiepoch([]*GsfaReader{newer, older})
	require.NoError(t, err)

	signatureAt := func(loc linkedlog.OffsetAndSizeAndSlot) solana.Signature { return sigs[loc.Offset-1] }

	tests := []struct {
		name   string
		before int // index in sigs, -1 for none
		until  int
		want   []int
	}{
		{name: "until the newest", before: -1, until: 0, want: nil},
		{name: "until in the newer epoch", before: -1, until: 2, want: []int{0, 1}},
		{name: "until in the older epoch", before: -1, until: 4, want: []int{0, 1, 2, 3}},
		{name: "until the first of the older epoch", before: -1, until: 3, want: []int{0, 1, 2}},
		{name: "before and until", before: 1, until: 4, want: []int{2, 3}},
		{name: "before equals until", before: 2, until: 2, want: nil},
		{name: "until newer than before", before: 4, until: 1, want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var before *solana.Signature
			if tt.before >= 0 {
				before = &sigs[tt.before]
			}
			var want []solana.Signature
			for _, i := range tt.want {
				want = append(want, sigs[i])
			}

			byEpoch, err := multi.GetBeforeUntil(context.Background(), pk, 100, before, &sigs[tt.until],
				func(_ uint64, loc linkedlog.OffsetAndSizeAndSlot) (*ipldbindcode.Transaction, error) {
					sig := signatureAt(loc)
					return &ipldbindcode.Transaction{Data: ipldbindcode.DataFrame{Data: append([]byte{1}, sig[:]...)}}, nil
				})
			require.NoError(t, err)
			var got []solana.Signature
			for _, epoch := range []uint64{1, 0} {
				for _, tx := range byEpoch[epoch] {
					sig, err := tx.Signature()
					require.NoError(t, err)
					got = append(got, sig)
				}
			}
			require.Equal(t, want, got)

			// The single epoch reader follows the same rule. It sees epoch 1 only.
			if tt.until < 3 && tt.before < 3 {
				locs, err := newer.GetBeforeUntil(context.Background(), pk, 100, before, &sigs[tt.until],
					func(loc linkedlog.OffsetAndSizeAndSlot) (solana.Signature, error) { return signatureAt(loc), nil })
				require.NoError(t, err)
				var single []solana.Signature
				for _, loc := range locs {
					single = append(single, signatureAt(loc))
				}
				require.Equal(t, want, single)
			}
		})
	}
}
