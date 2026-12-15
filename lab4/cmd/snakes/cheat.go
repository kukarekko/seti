package main

import "math"

var (
	x5Food bool
	cheatID int32
	extraGrow map[int32]int
)

func addFoodBonus(g *game, playerID int32) {
	if !x5Food || playerID != cheatID || g == nil { //условия срабатывания
		return
	}
	pl := g.player(playerID)
	if pl != nil {
		bonus := int32(4) //чит +4 (1 от tick())
		if pl.GetScore() <= math.MaxInt32-bonus {
			*pl.Score = pl.GetScore() + bonus
		} else {
			*pl.Score = math.MaxInt32
		}
	}
	if extraGrow == nil {
		extraGrow = make(map[int32]int)
	}
	extraGrow[playerID] += 4
}