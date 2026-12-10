// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package tel

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/genproto/googleapis/api/distribution"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	"google.golang.org/protobuf/types/known/timestamppb"

	monitoring "cloud.google.com/go/monitoring/apiv3/v2"
	monitoringpb "cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	metricpb "google.golang.org/genproto/googleapis/api/metric"
)

// maxTimeSeriesPerRequest is the most time series that Cloud Monitoring
// accepts in a single request.
const maxTimeSeriesPerRequest = 200

// exporter writes the built-in metrics to Cloud Monitoring as service time
// series. It replaces the deprecated Cloud Monitoring exporter from
// opentelemetry-operations-go and supports only the aggregations that the
// built-in metrics use: sums of int64 and histograms of float64.
//
// Every exporter of a Dialer shares one Cloud Monitoring client, which the
// exporter does not own: Shutdown leaves the client open, and the Dialer
// closes it in Dialer.Close after every exporter has flushed.
type exporter struct {
	client *monitoring.MetricClient
	// name is the project to write time series to, as projects/<PROJECT>.
	name string
	// resource is the monitored resource of every time series.
	resource *monitoredres.MonitoredResource
}

func newExporter(cl *monitoring.MetricClient, cfg Config) *exporter {
	return &exporter{
		client: cl,
		name:   "projects/" + cfg.ProjectID,
		resource: &monitoredres.MonitoredResource{
			Type: monitoredResource,
			Labels: map[string]string{
				ProjectID: cfg.ProjectID,
				Location:  cfg.Location,
				Cluster:   cfg.Cluster,
				Instance:  cfg.Instance,
				ClientID:  cfg.ClientID,
			},
		},
	}
}

// Temporality returns the default temporality, which is cumulative for
// every instrument kind.
func (e *exporter) Temporality(k sdkmetric.InstrumentKind) metricdata.Temporality {
	return sdkmetric.DefaultTemporalitySelector(k)
}

// Aggregation returns the default aggregation for the instrument kind.
func (e *exporter) Aggregation(k sdkmetric.InstrumentKind) sdkmetric.Aggregation {
	return sdkmetric.DefaultAggregationSelector(k)
}

// Export writes rm to Cloud Monitoring. Time series that cannot be converted
// are reported in the returned error, and the rest are still written.
func (e *exporter) Export(ctx context.Context, rm *metricdata.ResourceMetrics) error {
	var (
		tss  []*monitoringpb.TimeSeries
		errs []error
	)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			ts, err := e.toTimeSeries(m)
			tss = append(tss, ts...)
			errs = append(errs, err)
		}
	}
	for batch := range slices.Chunk(tss, maxTimeSeriesPerRequest) {
		errs = append(errs, e.client.CreateServiceTimeSeries(ctx, &monitoringpb.CreateTimeSeriesRequest{
			Name:       e.name,
			TimeSeries: batch,
		}))
	}
	return errors.Join(errs...)
}

// ForceFlush is a no-op: the exporter holds no state.
func (e *exporter) ForceFlush(ctx context.Context) error {
	return ctx.Err()
}

// Shutdown is a no-op: it leaves the shared client open.
func (e *exporter) Shutdown(ctx context.Context) error {
	return ctx.Err()
}

// toTimeSeries converts each data point of m into a time series.
func (e *exporter) toTimeSeries(m metricdata.Metrics) ([]*monitoringpb.TimeSeries, error) {
	var (
		tss  []*monitoringpb.TimeSeries
		errs []error
	)
	switch data := m.Data.(type) {
	case metricdata.Sum[int64]:
		for _, p := range data.DataPoints {
			ts, err := e.sumToTimeSeries(m, p, data.IsMonotonic)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			tss = append(tss, ts)
		}
	case metricdata.Histogram[float64]:
		for _, p := range data.DataPoints {
			ts, err := e.histogramToTimeSeries(m, p)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			tss = append(tss, ts)
		}
	default:
		errs = append(errs, fmt.Errorf("metric %q has unsupported aggregation %T", m.Name, m.Data))
	}
	return tss, errors.Join(errs...)
}

// sumToTimeSeries converts a sum data point. A monotonic sum (a counter) is
// written as a cumulative metric. A non-monotonic sum (an up-down counter)
// may decrease, which a cumulative metric may not, so it is written as a
// gauge.
func (e *exporter) sumToTimeSeries(m metricdata.Metrics, p metricdata.DataPoint[int64], monotonic bool) (*monitoringpb.TimeSeries, error) {
	kind := metricpb.MetricDescriptor_CUMULATIVE
	interval, err := cumulativeInterval(p.StartTime, p.Time)
	if !monotonic {
		kind = metricpb.MetricDescriptor_GAUGE
		interval, err = gaugeInterval(p.Time)
	}
	if err != nil {
		return nil, err
	}
	return &monitoringpb.TimeSeries{
		Metric:      e.metric(m, p.Attributes),
		Resource:    e.resource,
		MetricKind:  kind,
		ValueType:   metricpb.MetricDescriptor_INT64,
		Unit:        m.Unit,
		Description: m.Description,
		Points: []*monitoringpb.Point{{
			Interval: interval,
			Value:    &monitoringpb.TypedValue{Value: &monitoringpb.TypedValue_Int64Value{Int64Value: p.Value}},
		}},
	}, nil
}

// histogramToTimeSeries converts a histogram data point into a cumulative
// distribution.
func (e *exporter) histogramToTimeSeries(m metricdata.Metrics, p metricdata.HistogramDataPoint[float64]) (*monitoringpb.TimeSeries, error) {
	interval, err := cumulativeInterval(p.StartTime, p.Time)
	if err != nil {
		return nil, err
	}
	counts := make([]int64, len(p.BucketCounts))
	for i, c := range p.BucketCounts {
		counts[i] = int64(c)
	}
	var mean float64
	if p.Count > 0 && !math.IsNaN(p.Sum) {
		mean = p.Sum / float64(p.Count)
	}
	return &monitoringpb.TimeSeries{
		Metric:      e.metric(m, p.Attributes),
		Resource:    e.resource,
		MetricKind:  metricpb.MetricDescriptor_CUMULATIVE,
		ValueType:   metricpb.MetricDescriptor_DISTRIBUTION,
		Unit:        m.Unit,
		Description: m.Description,
		Points: []*monitoringpb.Point{{
			Interval: interval,
			Value: &monitoringpb.TypedValue{Value: &monitoringpb.TypedValue_DistributionValue{
				DistributionValue: &distribution.Distribution{
					Count:        int64(p.Count),
					Mean:         mean,
					BucketCounts: counts,
					BucketOptions: &distribution.Distribution_BucketOptions{
						Options: &distribution.Distribution_BucketOptions_ExplicitBuckets{
							ExplicitBuckets: &distribution.Distribution_BucketOptions_Explicit{
								Bounds: p.Bounds,
							},
						},
					},
				},
			}},
		}},
	}, nil
}

// metric returns the Cloud Monitoring metric for m, labeled with attrs.
func (e *exporter) metric(m metricdata.Metrics, attrs attribute.Set) *metricpb.Metric {
	labels := make(map[string]string, attrs.Len())
	for _, kv := range attrs.ToSlice() {
		labels[string(kv.Key)] = kv.Value.String()
	}
	return &metricpb.Metric{
		Type:   meterName + "/" + m.Name,
		Labels: labels,
	}
}

// gaugeInterval returns the interval of a gauge point, which has only an
// end time.
func gaugeInterval(end time.Time) (*monitoringpb.TimeInterval, error) {
	endpb := timestamppb.New(end)
	if err := endpb.CheckValid(); err != nil {
		return nil, err
	}
	return &monitoringpb.TimeInterval{EndTime: endpb}, nil
}

// cumulativeInterval returns the interval of a cumulative point. Cloud
// Monitoring requires the end time of a cumulative point to be later than
// its start time, so the interval is at least a millisecond long.
func cumulativeInterval(start, end time.Time) (*monitoringpb.TimeInterval, error) {
	if end.Sub(start) <= time.Millisecond {
		end = start.Add(time.Millisecond)
	}
	startpb, endpb := timestamppb.New(start), timestamppb.New(end)
	if err := errors.Join(startpb.CheckValid(), endpb.CheckValid()); err != nil {
		return nil, err
	}
	return &monitoringpb.TimeInterval{StartTime: startpb, EndTime: endpb}, nil
}
