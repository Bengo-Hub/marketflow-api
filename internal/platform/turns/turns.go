// Package turns shares a job's limited runs fairly over a list that may be longer than one run.
package turns

// Take returns the items whose turn it is: all of them when they fit in limit, otherwise the next
// limit items in list order, starting where the run before stopped. turn counts the runs (a period
// number, so replicas and restarts agree without storing anything). The list must come in the same
// order every time.
func Take[T any](list []T, turn int64, limit int) []T {
	n := len(list)
	if limit <= 0 || n == 0 {
		return nil
	}
	if n <= limit {
		return list
	}
	if turn < 0 {
		turn = -turn
	}
	start := int(turn % int64(n) * int64(limit) % int64(n))
	out := make([]T, limit)
	for i := range out {
		out[i] = list[(start+i)%n]
	}
	return out
}
