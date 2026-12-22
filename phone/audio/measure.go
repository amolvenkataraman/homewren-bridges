// SPDX-License-Identifier: AGPL-3.0-or-later

package audio

import "math"

// Strength is how much of samples is the tone f, 0 to 1 (Goertzel).
func Strength(p []int16, f float64) float64 {
	if len(p) == 0 {
		return 0
	}
	c := 2 * math.Cos(2*math.Pi*f/Rate)
	var a, b, total float64
	for _, s := range p {
		x := float64(s)
		a, b = x+c*a-b, a
		total += x * x
	}
	if total == 0 {
		return 0
	}
	return math.Min(1, 2*(a*a+b*b-c*a*b)/(total*float64(len(p))))
}

// Share is the part of samples, in 100 ms pieces, that is mostly the tone f.
func Share(p []int16, f float64) float64 {
	n, hit := 0, 0
	for i := 0; i+800 <= len(p); i += 800 {
		n++
		if Strength(p[i:i+800], f) > 0.7 && Level(p[i:i+800]) > 0.02 {
			hit++
		}
	}
	if n == 0 {
		return 0
	}
	return float64(hit) / float64(n)
}
