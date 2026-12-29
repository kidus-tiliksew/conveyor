package governedpath

import (
	"strings"
	"unicode/utf8"
)

// step is one element of a glob in the dialect that Compile translates.
type step struct {
	kind    stepKind
	literal rune
}

type stepKind int

const (
	stepLiteral stepKind = iota
	// stepOne is ?, one letter inside a segment.
	stepOne
	// stepSegment is *, any letters inside a segment.
	stepSegment
	// stepAny is ** at the end of a glob or before a letter.
	stepAny
	// stepFolders is **/, any number of whole leading folders.
	stepFolders
)

func parseSteps(glob string) []step {
	var steps []step
	for i := 0; i < len(glob); {
		switch {
		case strings.HasPrefix(glob[i:], "**/"):
			steps, i = append(steps, step{kind: stepFolders}), i+3
		case strings.HasPrefix(glob[i:], "**"):
			steps, i = append(steps, step{kind: stepAny}), i+2
		case glob[i] == '*':
			steps, i = append(steps, step{kind: stepSegment}), i+1
		case glob[i] == '?':
			steps, i = append(steps, step{kind: stepOne}), i+1
		default:
			letter, size := utf8.DecodeRuneInString(glob[i:])
			steps, i = append(steps, step{literal: letter}), i+size
		}
	}
	return steps
}

// position is a place inside a glob. inside is true while the walk is within
// the folders that one **/ covers.
type position struct {
	index  int
	inside bool
}

// move reads one letter: the literal, or else any letter, except a slash when
// segment is true.
type move struct {
	next    position
	literal rune
	exact   bool
	segment bool
}

// expand returns the moves that read a letter from p, and whether the glob can
// end at p.
func expand(steps []step, p position) (moves []move, ends bool) {
	if p.inside {
		return []move{{next: p}, {next: position{index: p.index + 1}, literal: '/', exact: true}}, false
	}
	for i := p.index; i < len(steps); i++ {
		here, after := position{index: i}, position{index: i + 1}
		switch steps[i].kind {
		case stepLiteral:
			return append(moves, move{next: after, literal: steps[i].literal, exact: true}), false
		case stepOne:
			return append(moves, move{next: after, segment: true}), false
		case stepSegment:
			moves = append(moves, move{next: here, segment: true})
		case stepAny:
			moves = append(moves, move{next: here})
		case stepFolders:
			inside := position{index: i, inside: true}
			moves = append(moves, move{next: inside}, move{next: after, literal: '/', exact: true})
		}
	}
	return moves, true
}

func sharesLetter(a, b move) bool {
	switch {
	case a.exact && b.exact:
		return a.literal == b.literal
	case a.exact:
		return !b.segment || a.literal != '/'
	case b.exact:
		return !a.segment || b.literal != '/'
	}
	return true
}

// Overlap reports whether some path matches both globs. It walks both globs
// together one letter at a time, so it needs no list of real files.
func Overlap(a, b string) bool {
	left, right := parseSteps(a), parseSteps(b)
	type pair struct{ left, right position }
	start := pair{}
	seen, queue := map[pair]bool{start: true}, []pair{start}
	for len(queue) > 0 {
		at := queue[0]
		queue = queue[1:]
		leftMoves, leftEnds := expand(left, at.left)
		rightMoves, rightEnds := expand(right, at.right)
		if leftEnds && rightEnds {
			return true
		}
		for _, l := range leftMoves {
			for _, r := range rightMoves {
				next := pair{l.next, r.next}
				if sharesLetter(l, r) && !seen[next] {
					seen[next] = true
					queue = append(queue, next)
				}
			}
		}
	}
	return false
}
