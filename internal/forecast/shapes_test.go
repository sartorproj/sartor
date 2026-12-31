/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package forecast

import (
	"math"
	"math/rand/v2"
	"time"
)

// All load in these tests is made up. Real load repeats less well.

// monday is the start of all made-up load.
var monday = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

// shape returns the load in cores without noise. hour is that of the day in local time
// and weekday starts with 0 for Monday.
type shape func(day, weekday int, hour float64) float64

func bump(hour, from, to, soft float64) float64 {
	return 1/(1+math.Exp(-(hour-from)/soft)) - 1/(1+math.Exp(-(hour-to)/soft))
}

func smooth(_, _ int, hour float64) float64 { return 6 - 4*math.Cos(2*math.Pi*(hour-3)/24) }

func office(_, weekday int, hour float64) float64 {
	if weekday >= 5 {
		return 1.2
	}
	return 1.2 + 9*bump(hour, 8, 18, 0.3)
}

// The test week is the last one of a series.
var shapes = []struct {
	name string
	of   func(days int) shape
}{
	{"smooth day", func(int) shape { return smooth }},
	{"quiet weekend", func(int) shape { return office }},
	{"sharp start", func(int) shape {
		return func(_, _ int, hour float64) float64 {
			if hour >= 8 && hour < 20 {
				return 10
			}
			return 1.5
		}
	}},
	{"nightly job", func(int) shape {
		return func(_, _ int, hour float64) float64 {
			if hour >= 2 && hour < 3 {
				return 9
			}
			return 2
		}
	}},
	{"growth", func(int) shape {
		return func(day, weekday int, hour float64) float64 {
			return smooth(day, weekday, hour) * math.Pow(1.02, float64(day)) / 1.5
		}
	}},
	{"level up", func(days int) shape {
		return func(day, weekday int, hour float64) float64 {
			if day >= days-7 {
				return 1.6 * office(day, weekday, hour)
			}
			return office(day, weekday, hour)
		}
	}},
	{"holiday", func(days int) shape {
		return func(day, weekday int, hour float64) float64 {
			if day == days-5 {
				return 1.2
			}
			return office(day, weekday, hour)
		}
	}},
	{"flat", func(int) shape { return func(int, int, float64) float64 { return 5 } }},
	{"bursts", nil},
}

func shapeOf(name string, days int) shape {
	for _, s := range shapes {
		if s.name == name && s.of != nil {
			return s.of(days)
		}
	}
	return nil
}

// madeUp returns days of load. Its noise is a share of the load that changes slowly, as
// that of real load does. zone is where the days begin.
func madeUp(name string, days int, noise float64, seed uint64, zone *time.Location) Load {
	random := rand.New(rand.NewPCG(seed, 7))
	l := NewLoad(monday, monday.Add(time.Duration(days)*day))
	s := shapeOf(name, days)
	drift, burst := 0.0, 0
	for i := range l.Values {
		drift = 0.9*drift + math.Sqrt(1-0.81)*noise*random.NormFloat64()
		at := l.Time(i).In(zone)
		v := 2.0
		if s != nil {
			v = s(i/(24*stepsPerHour), (int(at.Weekday())+6)%7, float64(at.Hour())+float64(at.Minute())/60)
		} else {
			if burst == 0 && random.Float64() < 0.01 {
				burst = 3 + random.IntN(6)
			}
			if burst > 0 {
				burst--
				v = 10
			}
		}
		l.Values[i] = max(0, v*(1+drift))
	}
	return l
}
