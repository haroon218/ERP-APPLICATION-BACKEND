package dec

import "testing"

func TestAllocateSumsExactly(t *testing.T) {
	cases := []struct {
		total   string
		weights []string
		want    []string
	}{
		{"10000", []string{"30000", "9000"}, []string{"7692.3077", "2307.6923"}},
		{"3000", []string{"10", "20"}, []string{"1000", "2000"}},
		{"100", []string{"1", "1", "1"}, []string{"33.3334", "33.3333", "33.3333"}},
		{"0.0001", []string{"1", "1"}, []string{"0.0001", "0"}},
		{"50", []string{"0", "0"}, []string{"25", "25"}},
	}
	for _, c := range cases {
		ws := make([]Decimal, len(c.weights))
		for i, w := range c.weights {
			ws[i] = S(w)
		}
		got := Allocate(S(c.total), ws)
		sum := Zero
		for i, g := range got {
			sum = sum.Add(g)
			if !g.Equal(S(c.want[i])) {
				t.Errorf("Allocate(%s,%v)[%d] = %s, want %s", c.total, c.weights, i, g, c.want[i])
			}
		}
		if !sum.Equal(S(c.total)) {
			t.Errorf("Allocate(%s,%v) sums to %s", c.total, c.weights, sum)
		}
	}
}
