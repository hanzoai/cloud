// Copyright 2026 Hanzo AI Inc. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package host

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	luxmetric "lux.network/metric"
)

// metricReader is the reader of the meter provider this process installed, nil
// before one is.
var metricReader atomic.Pointer[sdkmetric.ManualReader]

// ReadMetrics is every measurement this process holds now, in the family model the
// o11y store's writer and its ZAP receiver both take: the installed meter provider's
// instruments, and those declared in luxmetric.DefaultRegistry, where the modules
// this process embeds declare theirs. An error comes with whatever could be read.
func ReadMetrics(ctx context.Context) ([]*luxmetric.MetricFamily, error) {
	var (
		fams []*luxmetric.MetricFamily
		errs []error
	)
	if r := metricReader.Load(); r != nil {
		var rm metricdata.ResourceMetrics
		errs = append(errs, r.Collect(ctx, &rm))
		read, err := families(rm)
		fams, errs = read, append(errs, err)
	}
	declared, err := luxmetric.DefaultRegistry.Gather()
	errs = append(errs, err)
	taken := map[string]bool{}
	for _, f := range fams {
		taken[f.Name] = true
	}
	for _, f := range declared {
		switch {
		case len(f.Metrics) == 0:
		case taken[f.Name]:
			errs = append(errs, fmt.Errorf("metric %s: declared by the meter provider and by the default registry", f.Name))
		default:
			fams = append(fams, f)
		}
	}
	return fams, errors.Join(errs...)
}

// families restates one collection. Instruments of one name from several scopes are
// one family, and the first of two samples with the same labels is the one kept: the
// store would otherwise hold two values for one series at one instant.
func families(rm metricdata.ResourceMetrics) ([]*luxmetric.MetricFamily, error) {
	var (
		out  []*luxmetric.MetricFamily
		errs []error
	)
	byName := map[string]*luxmetric.MetricFamily{}
	seen := map[string]map[attribute.Distinct]bool{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			kind, points, ok := samples(m.Data)
			if !ok {
				errs = append(errs, fmt.Errorf("metric %s: no family holds a %T", m.Name, m.Data))
				continue
			}
			f := byName[m.Name]
			if f == nil {
				f = &luxmetric.MetricFamily{Name: m.Name, Help: m.Description, Type: kind}
				byName[m.Name], seen[m.Name] = f, map[attribute.Distinct]bool{}
			}
			if f.Type != kind {
				errs = append(errs, fmt.Errorf("metric %s: declared as two types", m.Name))
				continue
			}
			for _, p := range points {
				id := p.attrs.Equivalent()
				if seen[m.Name][id] {
					errs = append(errs, fmt.Errorf("metric %s: two samples of one series", m.Name))
					continue
				}
				seen[m.Name][id] = true
				if len(f.Metrics) == 0 {
					out = append(out, f)
				}
				f.Metrics = append(f.Metrics, luxmetric.Metric{Labels: labels(p.attrs), Value: p.value})
			}
		}
	}
	return out, errors.Join(errs...)
}

// sample is one series' value at the collection.
type sample struct {
	attrs attribute.Set
	value luxmetric.MetricValue
}

// samples is an aggregation's family type and its series, false for an aggregation
// no family has.
func samples(data metricdata.Aggregation) (luxmetric.MetricType, []sample, bool) {
	switch d := data.(type) {
	case metricdata.Gauge[int64]:
		return luxmetric.MetricTypeGauge, numbers(d.DataPoints), true
	case metricdata.Gauge[float64]:
		return luxmetric.MetricTypeGauge, numbers(d.DataPoints), true
	case metricdata.Sum[int64]:
		return sumType(d.IsMonotonic), numbers(d.DataPoints), true
	case metricdata.Sum[float64]:
		return sumType(d.IsMonotonic), numbers(d.DataPoints), true
	case metricdata.Histogram[int64]:
		return luxmetric.MetricTypeHistogram, histograms(d.DataPoints), true
	case metricdata.Histogram[float64]:
		return luxmetric.MetricTypeHistogram, histograms(d.DataPoints), true
	default:
		return luxmetric.MetricTypeUntyped, nil, false
	}
}

// sumType is a counter only while the sum never goes down.
func sumType(monotonic bool) luxmetric.MetricType {
	if monotonic {
		return luxmetric.MetricTypeCounter
	}
	return luxmetric.MetricTypeGauge
}

func numbers[N int64 | float64](in []metricdata.DataPoint[N]) []sample {
	out := make([]sample, 0, len(in))
	for _, p := range in {
		out = append(out, sample{attrs: p.Attributes, value: luxmetric.MetricValue{Value: float64(p.Value)}})
	}
	return out
}

// histograms accumulates each bucket over those below it. The overflow bucket has no
// bound to state; it is SampleCount less the last bucket.
func histograms[N int64 | float64](in []metricdata.HistogramDataPoint[N]) []sample {
	out := make([]sample, 0, len(in))
	for _, p := range in {
		v := luxmetric.MetricValue{SampleCount: p.Count, SampleSum: float64(p.Sum)}
		var below uint64
		for i, bound := range p.Bounds {
			below += p.BucketCounts[i]
			v.Buckets = append(v.Buckets, luxmetric.Bucket{UpperBound: bound, CumulativeCount: below})
		}
		out = append(out, sample{attrs: p.Attributes, value: v})
	}
	return out
}

func labels(set attribute.Set) []luxmetric.LabelPair {
	out := make([]luxmetric.LabelPair, 0, set.Len())
	for _, kv := range set.ToSlice() {
		out = append(out, luxmetric.LabelPair{Name: string(kv.Key), Value: kv.Value.Emit()})
	}
	return out
}
