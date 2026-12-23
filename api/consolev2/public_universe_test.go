package consolev2

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUniverseRank(t *testing.T) {
	require.Equal(t, []string{"Abcde", "aBCDE"}, universePins(" Abcde,wrong-id, aBCDE"))
	agent := func(id string) universeAgent { return universeAgent{ShortID: id, AgentName: "same name"} }
	pin, one, two, newcomer, sample := agent("Abcde"), agent("aBCDE"), agent("other"), agent("newer"), agent("Mixed")
	got := rankUniverse([4][]universeAgent{{pin}, {pin, one, two}, {newcomer}, {sample, two}})
	require.Equal(t, []universeAgent{pin, one, newcomer, two, sample}, got)
	require.Empty(t, rankUniverse([4][]universeAgent{}))
	var groups [4][]universeAgent
	for i := 0; i < 100; i++ {
		groups[3] = append(groups[3], agent("aaa"+string(rune('a'+i/10))+string(rune('a'+i%10))))
	}
	require.Len(t, rankUniverse(groups), universeLimit)
}
