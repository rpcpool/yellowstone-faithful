package solanablockrewards

import (
	"testing"

	"github.com/rpcpool/yellowstone-faithful/third_party/solana_proto/confirmed_block"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func TestRewardsToUi(t *testing.T) {
	rewards := &confirmed_block.Rewards{
		Rewards: []*confirmed_block.Reward{
			{Pubkey: "a", Lamports: 1, PostBalance: 2, RewardType: confirmed_block.RewardType_Fee},
			{Pubkey: "b", Lamports: -3, PostBalance: 4, RewardType: confirmed_block.RewardType_DeactivatedStake},
			{Pubkey: "c", Lamports: -5, PostBalance: 6, RewardType: confirmed_block.RewardType_VATDebit},
			{Pubkey: "d", Lamports: 7, PostBalance: 8, RewardType: confirmed_block.RewardType_Voting, Commission: "10"},
			{Pubkey: "e", Lamports: 9, PostBalance: 10, RewardType: confirmed_block.RewardType(99)},
			{Pubkey: "f", Lamports: 11, PostBalance: 12, RewardType: confirmed_block.RewardType_Staking, CommissionBps: "600"},
			{Pubkey: "g", Lamports: 13, PostBalance: 14, RewardType: confirmed_block.RewardType_Voting, Commission: "10", CommissionBps: "not-a-number"},
			{Pubkey: "h", Lamports: 15, PostBalance: 16, RewardType: confirmed_block.RewardType_Voting, CommissionBps: "65536"},
		},
		NumPartitions: &confirmed_block.NumPartitions{NumPartitions: 43},
	}
	arr, numPartitions, err := RewardsToUi(rewards)
	require.NoError(t, err)
	defer arr.Put()
	require.NotNil(t, numPartitions)
	require.Equal(t, uint64(43), *numPartitions)

	got, err := arr.MarshalJSON()
	require.NoError(t, err)
	require.JSONEq(t, `[
		{"pubkey":"a","lamports":1,"postBalance":2,"rewardType":"Fee","commission":null},
		{"pubkey":"b","lamports":-3,"postBalance":4,"rewardType":"DeactivatedStake","commission":null},
		{"pubkey":"c","lamports":-5,"postBalance":6,"rewardType":"VATDebit","commission":null},
		{"pubkey":"d","lamports":7,"postBalance":8,"rewardType":"Voting","commission":10},
		{"pubkey":"e","lamports":9,"postBalance":10,"rewardType":null,"commission":null},
		{"pubkey":"f","lamports":11,"postBalance":12,"rewardType":"Staking","commission":null,"commissionBps":600},
		{"pubkey":"g","lamports":13,"postBalance":14,"rewardType":"Voting","commission":10},
		{"pubkey":"h","lamports":15,"postBalance":16,"rewardType":"Voting","commission":null}
	]`, string(got))

	_, numPartitions, err = RewardsToUi(&confirmed_block.Rewards{})
	require.NoError(t, err)
	require.Nil(t, numPartitions)
}

// Rewards from slot 440208047, round-tripped through the protobuf schema, must
// match what agave 4.2 (api.mainnet-beta.solana.com) returns field for field.
func TestRewardsToUi_Agave42Parity(t *testing.T) {
	buf, err := proto.Marshal(&confirmed_block.Rewards{
		Rewards: []*confirmed_block.Reward{
			{Pubkey: "3ZFkP99s4GvhibGHUtQnF14bnZfmpDmbDd8xeUV37mC8", Lamports: 81902744, PostBalance: 279084185624, RewardType: confirmed_block.RewardType_DeactivatedStake, CommissionBps: "0"},
			{Pubkey: "7QAa1zpBW9ChPeCEbhPTFJJYSGvAd3ZrsGjHzVEh5KUe", Lamports: 282306, PostBalance: 1014515037, RewardType: confirmed_block.RewardType_DeactivatedStake, CommissionBps: "500"},
			{Pubkey: "1yZoa1UD9M1C3mZszg4u93qdAyr4as9Sb5JcWbKFbhg", Lamports: 2926, PostBalance: 12890522, RewardType: confirmed_block.RewardType_Staking, CommissionBps: "600"},
			{Pubkey: "Fc6NNdS2j3EmrWbU6Uqt6wsKB5ef72NjaWfNxKYbULGD", Lamports: 6483136, PostBalance: 1080495137981, RewardType: confirmed_block.RewardType_Fee},
		},
	})
	require.NoError(t, err)
	rewards, err := ParseRewards(buf)
	require.NoError(t, err)

	arr, _, err := RewardsToUi(rewards)
	require.NoError(t, err)
	defer arr.Put()
	got, err := arr.MarshalJSON()
	require.NoError(t, err)
	require.JSONEq(t, `[
		{"pubkey":"3ZFkP99s4GvhibGHUtQnF14bnZfmpDmbDd8xeUV37mC8","lamports":81902744,"postBalance":279084185624,"rewardType":"DeactivatedStake","commission":null,"commissionBps":0},
		{"pubkey":"7QAa1zpBW9ChPeCEbhPTFJJYSGvAd3ZrsGjHzVEh5KUe","lamports":282306,"postBalance":1014515037,"rewardType":"DeactivatedStake","commission":null,"commissionBps":500},
		{"pubkey":"1yZoa1UD9M1C3mZszg4u93qdAyr4as9Sb5JcWbKFbhg","lamports":2926,"postBalance":12890522,"rewardType":"Staking","commission":null,"commissionBps":600},
		{"pubkey":"Fc6NNdS2j3EmrWbU6Uqt6wsKB5ef72NjaWfNxKYbULGD","lamports":6483136,"postBalance":1080495137981,"rewardType":"Fee","commission":null}
	]`, string(got))
}
