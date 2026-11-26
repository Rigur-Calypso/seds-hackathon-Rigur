package sim

import "math/bits"

// bb is a 128-bit board mask for grids up to 128 cells (e.g. 11×11 = 121).
type bb struct {
	lo, hi uint64
}

func bbBit(c int) bb {
	u := uint(c)
	if u < 64 {
		return bb{lo: 1 << u}
	}
	return bb{hi: 1 << (u - 64)}
}

func (b *bb) set(c int) {
	u := uint(c)
	if u < 64 {
		b.lo |= 1 << u
	} else {
		b.hi |= 1 << (u - 64)
	}
}

func (b bb) has(c int) bool {
	u := uint(c)
	if u < 64 {
		return (b.lo>>u)&1 != 0
	}
	return (b.hi>>(u-64))&1 != 0
}

func (b bb) count() int           { return bits.OnesCount64(b.lo) + bits.OnesCount64(b.hi) }
func (b bb) intersects(o bb) bool { return ((b.lo & o.lo) | (b.hi & o.hi)) != 0 }
func (b *bb) orWith(o bb)         { b.lo |= o.lo; b.hi |= o.hi }
func (b *bb) andNot(o bb)         { b.lo &^= o.lo; b.hi &^= o.hi }

func (g *Game) expandBB(b bb) bb {
	w := g.bbShift
	cw := 64 - w
	rLo := b.lo << 1
	rHi := (b.hi << 1) | (b.lo >> 63)
	uLo := b.lo << w
	uHi := (b.hi << w) | (b.lo >> cw)
	lLo := (b.lo >> 1) | (b.hi << 63)
	lHi := b.hi >> 1
	dLo := (b.lo >> w) | (b.hi << cw)
	dHi := b.hi >> w
	return bb{
		lo: ((rLo & g.bbNotCol0.lo) | (lLo & g.bbNotColLast.lo) | uLo | dLo) & g.bbBoard.lo,
		hi: ((rHi & g.bbNotCol0.hi) | (lHi & g.bbNotColLast.hi) | uHi | dHi) & g.bbBoard.hi,
	}
}

// computeBitboard runs the temporal Voronoi fill using 128-bit bitmasks when
// safe (no hazards, no wrapping, no constrictor, <= 128 cells, no starvation
// or post-food own-body delay edge cases). Returns (res, true) on exact match,
// or (_, false) to fall back to the general queue BFS.
func (f *Fill) computeBitboard(st *State, focus int, cuts bool, robustScale float64, minExits int) (Result, bool) {
	var r Result
	for i := range r.FoodDist {
		r.FoodDist[i], r.FoodHealth[i] = -1, -1
	}
	g := st.G
	ns := st.N
	r.N = ns

	var lens [MaxSnakes]int32
	var snHealth [MaxSnakes]int32
	var ownBody [MaxSnakes]bb
	var headBB [MaxSnakes]bb
	var tailC [MaxSnakes]int16
	var frClean [MaxSnakes]bb
	var frFed [MaxSnakes]bb
	var allBody, allHeads bb
	var aliveMask uint8
	var maxFa int32

	// Populate bodies head-to-tail: fa = L-k is strictly decreasing, so the
	// first visit of a duplicated tail gets fa=2 and the second ignores it.
	for j := 0; j < ns; j++ {
		sn := &st.S[j]
		if !sn.Alive {
			continue
		}
		aliveMask |= 1 << uint(j)
		L := sn.Len
		lens[j] = L
		if L > maxFa {
			maxFa = L
		}
		h := sn.Health
		if h > MaxHealth {
			h = MaxHealth
		}
		snHealth[j] = h
		hd := sn.Head()
		hb := bbBit(int(hd))
		if allHeads.intersects(hb) {
			return r, false
		}
		allHeads.orWith(hb)
		headBB[j] = hb
		frClean[j] = hb
		tailC[j] = sn.Tail()
	}
	if int(maxFa) >= len(f.bbBuckets) {
		return r, false
	}
	clear(f.bbBuckets[1 : maxFa+1])

	for j := 0; j < ns; j++ {
		sn := &st.S[j]
		if !sn.Alive {
			continue
		}
		L := sn.Len
		var ob bb
		prevC := int16(-1)
		for k := int32(0); k < L; k++ {
			c := sn.Seg(k)
			bit := bbBit(int(c))
			if ob.intersects(bit) {
				// Only tail duplication (k == L-1 && c == prevC) is valid self-overlap.
				if !(k == L-1 && c == prevC) {
					return r, false
				}
				continue
			}
			if allBody.intersects(bit) {
				// Overlap between distinct snakes: fall back to general BFS.
				return r, false
			}
			ob.orWith(bit)
			allBody.orWith(bit)
			fa := L - k
			f.bbBuckets[fa].orWith(bit)
			prevC = c
		}
		ownBody[j] = ob
	}
	r.FreeCells = g.Cells - allBody.count()

	var foodBB bb
	for _, c := range st.foods {
		if st.food[c] {
			foodBB.set(int(c))
		}
	}

	var reach [MaxSnakes]bb
	var step1 [MaxSnakes]bb
	var maxEaten [MaxSnakes]int32
	claimed := allHeads
	occ := allBody
	active := aliveMask

	for t := int32(1); active != 0; t++ {
		for am := active; am != 0; am &= am - 1 {
			j := bits.TrailingZeros8(am)
			if t >= snHealth[j] {
				return r, false
			}
		}
		var freedThisTurn bb
		if t <= maxFa {
			freedThisTurn = f.bbBuckets[t]
			occ.andNot(freedThisTurn)
		}
		blockedLo := claimed.lo | occ.lo
		blockedHi := claimed.hi | occ.hi

		var nxClean [MaxSnakes]bb
		var nxFed [MaxSnakes]bb
		var nxAny bb
		newActive := uint8(0)
		for am := active; am != 0; am &= am - 1 {
			j := bits.TrailingZeros8(am)
			var rawClean, rawFed bb
			fc := frClean[j]
			if (fc.lo | fc.hi) != 0 {
				rawClean = g.expandBB(fc)
				rawClean.lo &^= blockedLo
				rawClean.hi &^= blockedHi
			}
			ff := frFed[j]
			if (ff.lo | ff.hi) != 0 {
				rawFed = g.expandBB(ff)
				rawFed.lo &^= blockedLo
				rawFed.hi &^= blockedHi
				if (rawFed.lo&ownBody[j].lo)|(rawFed.hi&ownBody[j].hi) != 0 {
					if maxEaten[j] >= 2 || (rawFed.lo&ownBody[j].lo&freedThisTurn.lo)|(rawFed.hi&ownBody[j].hi&freedThisTurn.hi) != 0 {
						return r, false
					}
				}
			}

			nxbLo := rawClean.lo | rawFed.lo
			nxbHi := rawClean.hi | rawFed.hi
			if (nxbLo | nxbHi) == 0 {
				continue
			}

			// Food transitions: clean hitting food enters fed; fed hitting food bumps maxEaten.
			cleanFoodLo := rawClean.lo & foodBB.lo
			cleanFoodHi := rawClean.hi & foodBB.hi
			if (cleanFoodLo | cleanFoodHi) != 0 {
				if r.FoodDist[j] < 0 {
					r.FoodDist[j] = int(t)
					r.FoodHealth[j] = int(snHealth[j] - t)
				}
				if maxEaten[j] < 1 {
					maxEaten[j] = 1
				}
			}
			if (rawFed.lo&foodBB.lo)|(rawFed.hi&foodBB.hi) != 0 {
				maxEaten[j]++
			}

			nxClean[j] = bb{lo: rawClean.lo &^ cleanFoodLo, hi: rawClean.hi &^ cleanFoodHi}
			nxFed[j] = bb{lo: rawFed.lo | cleanFoodLo, hi: rawFed.hi | cleanFoodHi}
			nxAny.lo |= nxbLo
			nxAny.hi |= nxbHi
			newActive |= 1 << uint(j)
			reach[j].lo |= nxbLo
			reach[j].hi |= nxbHi
			if t == 1 {
				step1[j] = bb{lo: nxbLo, hi: nxbHi}
			}
		}
		claimed.orWith(nxAny)
		frClean = nxClean
		frFed = nxFed
		active = newActive
	}

	// Prefix/suffix ORs give anyOther[j] in O(1) without quadratic loops.
	var pref, suff [MaxSnakes]bb
	for j := 1; j < ns; j++ {
		pref[j] = pref[j-1]
		pref[j].orWith(reach[j-1])
	}
	for j := ns - 2; j >= 0; j-- {
		suff[j] = suff[j+1]
		suff[j].orWith(reach[j+1])
	}

	for j := 0; j < ns; j++ {
		if (aliveMask & (1 << uint(j))) == 0 {
			continue
		}
		rj := reach[j]
		other := bb{lo: pref[j].lo | suff[j].lo, hi: pref[j].hi | suff[j].hi}
		r.OwnReleased[j] = bb{lo: rj.lo & ownBody[j].lo, hi: rj.hi & ownBody[j].hi}.count()
		r.Guaranteed[j] = bb{lo: rj.lo &^ other.lo, hi: rj.hi &^ other.hi}.count()
		contested := bb{lo: rj.lo & other.lo, hi: rj.hi & other.hi}
		r.Contested[j] = contested.count()

		var reachEqOrLonger, step1EqOrLonger bb
		lj := lens[j]
		for am := aliveMask &^ (1 << uint(j)); am != 0; am &= am - 1 {
			k := bits.TrailingZeros8(am)
			if lens[k] >= lj {
				reachEqOrLonger.orWith(reach[k])
				step1EqOrLonger.orWith(step1[k])
			}
		}
		r.Attack[j] = bb{lo: contested.lo &^ reachEqOrLonger.lo, hi: contested.hi &^ reachEqOrLonger.hi}.count()
		r.SafeExits[j] = step1[j].count()
		r.ExitsUncontested[j] = bb{lo: step1[j].lo &^ step1EqOrLonger.lo, hi: step1[j].hi &^ step1EqOrLonger.hi}.count()
		r.Trapped[j] = r.Reach(j) < int(lj)
		tc := int(tailC[j])
		r.CanReachTail[j] = rj.has(tc) || headBB[j].has(tc)
	}

	if cuts && focus >= 0 && focus < ns && st.S[focus].Alive {
		reachFocus := r.Reach(focus)
		if robustScale > 0 && float64(reachFocus) >= robustScale*float64(lens[focus]) && r.SafeExits[focus] >= minExits {
			r.Robust = reachFocus
		} else {
			oppMask := bb{lo: pref[focus].lo | suff[focus].lo, hi: pref[focus].hi | suff[focus].hi}
			oppHeads := bb{lo: allHeads.lo &^ headBB[focus].lo, hi: allHeads.hi &^ headBB[focus].hi}
			oppMask.orWith(oppHeads)
			oppSealable := g.expandBB(oppMask)
			oppSealable.orWith(oppMask)
			r.Robust, r.CutCells = f.articulationBB(st, focus, reach[focus], oppSealable, reachFocus)
		}
	} else {
		r.Robust = r.Reach(0)
	}
	return r, true
}

func (f *Fill) articulationBB(st *State, focus int, focusReach, oppSealable bb, reach int) (robust, cuts int) {
	g := st.G
	n := g.Cells
	if len(f.disc) != n {
		f.disc, f.sep = make([]int32, n), make([]int32, n)
	}
	f.low, f.sub, f.parent = fit32(f.low, n), fit32(f.sub, n), fit32(f.parent, n)
	disc, low, sub, sep, parent := f.disc, f.low, f.sub, f.sep, f.parent
	nbr := g.Nbr
	root := int32(st.S[focus].Head())
	timer := int32(1)
	disc[root], low[root], sub[root], parent[root] = 1, 1, 1, -1
	visited := append(f.visited[:0], root)
	stack := append(f.stack[:0], frame{root, 0})
	for len(stack) > 0 {
		top := &stack[len(stack)-1]
		if top.d < 4 {
			nb := int32(nbr[top.c][top.d])
			top.d++
			if nb < 0 || (nb != root && !focusReach.has(int(nb))) {
				continue
			}
			if disc[nb] == 0 {
				timer++
				disc[nb], low[nb], sub[nb], parent[nb] = timer, timer, 1, top.c
				visited = append(visited, nb)
				stack = append(stack, frame{nb, 0})
			} else if nb != parent[top.c] && disc[nb] < low[top.c] {
				low[top.c] = disc[nb]
			}
			continue
		}
		c := top.c
		stack = stack[:len(stack)-1]
		par := parent[c]
		if par < 0 {
			continue
		}
		if low[c] < low[par] {
			low[par] = low[c]
		}
		sub[par] += sub[c]
		if par != root && low[c] >= disc[par] {
			sep[par] += sub[c]
		}
	}
	f.stack = stack

	worst := 0
	for _, c := range visited {
		if sep[c] != 0 {
			cuts++
			if pocket := int(sep[c]) + 1; pocket > worst && oppSealable.has(int(c)) {
				worst = pocket
			}
		}
		disc[c], sep[c] = 0, 0
	}
	f.visited = visited
	robust = reach - worst
	if robust < 0 {
		robust = 0
	}
	return robust, cuts
}
