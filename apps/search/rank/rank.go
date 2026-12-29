package rank

import shared "hanzo.ai/cloud/client/search/rank"

// Keep the original rank API for the code and knowledge corpora.
const K = shared.K

type List[T comparable] = shared.List[T]
type Origin = shared.Origin
type Fused[T comparable] = shared.Fused[T]

func RRF[T comparable](lists []List[T], limit int) []Fused[T] {
	return shared.RRF(lists, limit)
}
