package turns

import "testing"

// With more items than one run takes, every item gets its turn within the fewest runs possible,
// whichever run comes first.
func TestTakeReachesEveryItem(t *testing.T) {
	for _, n := range []int{1, 7, 100, 101, 250, 333} {
		list := make([]int, n)
		for i := range list {
			list[i] = i
		}
		runs := int64((n + 99) / 100)
		for _, first := range []int64{0, 17, 982736} {
			seen := map[int]bool{}
			for turn := first; turn < first+runs; turn++ {
				got := Take(list, turn, 100)
				if len(got) != min(n, 100) {
					t.Fatalf("%d items: a run takes %d", n, len(got))
				}
				for _, v := range got {
					seen[v] = true
				}
			}
			if len(seen) != n {
				t.Errorf("%d items from run %d: only %d taken in %d runs", n, first, len(seen), runs)
			}
		}
	}
	if Take([]int{}, 3, 100) != nil || Take([]int{1}, 3, 0) != nil {
		t.Error("nothing to take")
	}
}
