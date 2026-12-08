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
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/genproto/googleapis/api/distribution"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/timestamppb"

	monitoringpb "cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	metricpb "google.golang.org/genproto/googleapis/api/metric"
)

func TestExporterToTimeSeries(t *testing.T) {
	e := newExporter(nil, Config{
		ProjectID: "my-project",
		Location:  "my-region",
		Cluster:   "my-cluster",
		Instance:  "my-instance",
		ClientID:  "my-uid",
	})
	wantResource := &monitoredres.MonitoredResource{
		Type: "alloydb.googleapis.com/InstanceClient",
		Labels: map[string]string{
			"project_id":  "my-project",
			"location":    "my-region",
			"cluster_id":  "my-cluster",
			"instance_id": "my-instance",
			"client_uid":  "my-uid",
		},
	}
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(time.Minute)
	attrs := attribute.NewSet(
		attribute.String(connectorType, connectorTypeGo),
		attribute.Bool(isCacheHit, true),
	)
	wantMetric := func(name string) *metricpb.Metric {
		return &metricpb.Metric{
			Type:   "alloydb.googleapis.com/client/connector/" + name,
			Labels: map[string]string{"connector_type": "go", "is_cache_hit": "true"},
		}
	}
	interval := func(start, end time.Time) *monitoringpb.TimeInterval {
		i := &monitoringpb.TimeInterval{EndTime: timestamppb.New(end)}
		if !start.IsZero() {
			i.StartTime = timestamppb.New(start)
		}
		return i
	}
	int64Value := func(v int64) *monitoringpb.TypedValue {
		return &monitoringpb.TypedValue{Value: &monitoringpb.TypedValue_Int64Value{Int64Value: v}}
	}

	tcs := []struct {
		desc string
		in   metricdata.Metrics
		want *monitoringpb.TimeSeries
	}{
		{
			desc: "counter is cumulative",
			in: metricdata.Metrics{
				Name: "dial_count",
				Data: metricdata.Sum[int64]{
					IsMonotonic: true,
					DataPoints: []metricdata.DataPoint[int64]{
						{Attributes: attrs, StartTime: start, Time: end, Value: 3},
					},
				},
			},
			want: &monitoringpb.TimeSeries{
				Metric:     wantMetric("dial_count"),
				Resource:   wantResource,
				MetricKind: metricpb.MetricDescriptor_CUMULATIVE,
				ValueType:  metricpb.MetricDescriptor_INT64,
				Points:     []*monitoringpb.Point{{Interval: interval(start, end), Value: int64Value(3)}},
			},
		},
		{
			// Cloud Monitoring rejects a cumulative point whose end time
			// is not after its start time.
			desc: "counter interval is at least a millisecond",
			in: metricdata.Metrics{
				Name: "dial_count",
				Data: metricdata.Sum[int64]{
					IsMonotonic: true,
					DataPoints: []metricdata.DataPoint[int64]{
						{Attributes: attrs, StartTime: start, Time: start, Value: 1},
					},
				},
			},
			want: &monitoringpb.TimeSeries{
				Metric:     wantMetric("dial_count"),
				Resource:   wantResource,
				MetricKind: metricpb.MetricDescriptor_CUMULATIVE,
				ValueType:  metricpb.MetricDescriptor_INT64,
				Points: []*monitoringpb.Point{{
					Interval: interval(start, start.Add(time.Millisecond)),
					Value:    int64Value(1),
				}},
			},
		},
		{
			desc: "up-down counter is a gauge",
			in: metricdata.Metrics{
				Name: "open_connections",
				Data: metricdata.Sum[int64]{
					IsMonotonic: false,
					DataPoints: []metricdata.DataPoint[int64]{
						{Attributes: attrs, StartTime: start, Time: end, Value: -1},
					},
				},
			},
			want: &monitoringpb.TimeSeries{
				Metric:     wantMetric("open_connections"),
				Resource:   wantResource,
				MetricKind: metricpb.MetricDescriptor_GAUGE,
				ValueType:  metricpb.MetricDescriptor_INT64,
				Points:     []*monitoringpb.Point{{Interval: interval(time.Time{}, end), Value: int64Value(-1)}},
			},
		},
		{
			desc: "histogram is a cumulative distribution",
			in: metricdata.Metrics{
				Name: "dial_latencies",
				Data: metricdata.Histogram[float64]{
					DataPoints: []metricdata.HistogramDataPoint[float64]{{
						Attributes:   attrs,
						StartTime:    start,
						Time:         end,
						Count:        4,
						Sum:          30,
						Bounds:       []float64{5, 10},
						BucketCounts: []uint64{1, 2, 1},
					}},
				},
			},
			want: &monitoringpb.TimeSeries{
				Metric:     wantMetric("dial_latencies"),
				Resource:   wantResource,
				MetricKind: metricpb.MetricDescriptor_CUMULATIVE,
				ValueType:  metricpb.MetricDescriptor_DISTRIBUTION,
				Points: []*monitoringpb.Point{{
					Interval: interval(start, end),
					Value: &monitoringpb.TypedValue{Value: &monitoringpb.TypedValue_DistributionValue{
						DistributionValue: &distribution.Distribution{
							Count:        4,
							Mean:         7.5,
							BucketCounts: []int64{1, 2, 1},
							BucketOptions: &distribution.Distribution_BucketOptions{
								Options: &distribution.Distribution_BucketOptions_ExplicitBuckets{
									ExplicitBuckets: &distribution.Distribution_BucketOptions_Explicit{
										Bounds: []float64{5, 10},
									},
								},
							},
						},
					}},
				}},
			},
		},
		{
			desc: "empty histogram has a zero mean",
			in: metricdata.Metrics{
				Name: "dial_latencies",
				Data: metricdata.Histogram[float64]{
					DataPoints: []metricdata.HistogramDataPoint[float64]{{
						Attributes:   attrs,
						StartTime:    start,
						Time:         end,
						Bounds:       []float64{5},
						BucketCounts: []uint64{0, 0},
					}},
				},
			},
			want: &monitoringpb.TimeSeries{
				Metric:     wantMetric("dial_latencies"),
				Resource:   wantResource,
				MetricKind: metricpb.MetricDescriptor_CUMULATIVE,
				ValueType:  metricpb.MetricDescriptor_DISTRIBUTION,
				Points: []*monitoringpb.Point{{
					Interval: interval(start, end),
					Value: &monitoringpb.TypedValue{Value: &monitoringpb.TypedValue_DistributionValue{
						DistributionValue: &distribution.Distribution{
							BucketCounts: []int64{0, 0},
							BucketOptions: &distribution.Distribution_BucketOptions{
								Options: &distribution.Distribution_BucketOptions_ExplicitBuckets{
									ExplicitBuckets: &distribution.Distribution_BucketOptions_Explicit{
										Bounds: []float64{5},
									},
								},
							},
						},
					}},
				}},
			},
		},
	}
	for _, tc := range tcs {
		t.Run(tc.desc, func(t *testing.T) {
			got, err := e.toTimeSeries(tc.in)
			if err != nil {
				t.Fatalf("toTimeSeries() error = %v", err)
			}
			if diff := cmp.Diff([]*monitoringpb.TimeSeries{tc.want}, got, protocmp.Transform()); diff != "" {
				t.Errorf("toTimeSeries() mismatch (-want, +got):\n%s", diff)
			}
		})
	}

	t.Run("unsupported aggregation", func(t *testing.T) {
		_, err := e.toTimeSeries(metricdata.Metrics{
			Name: "some_gauge",
			Data: metricdata.Gauge[int64]{
				DataPoints: []metricdata.DataPoint[int64]{{Time: end, Value: 1}},
			},
		})
		if err == nil {
			t.Fatal("toTimeSeries() error = nil, want an error")
		}
	})
}
