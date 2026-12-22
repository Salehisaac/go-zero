package logx

import (
	"context"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/zeromicro/go-zero/core/sysx"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/encoding/gzip"
	"google.golang.org/grpc/metadata"
)

// ponytail: hand-rolled OTLP client on the proto package go-zero already depends on, because the
// OTel log SDK needs Go 1.25; switch to otlploggrpc + sdk/log after the Go upgrade.
// Fixed sizes: move them into OtelConf if a service needs different ones.
const (
	otelQueueSize     = 8192
	otelBatchSize     = 512
	otelFlushInterval = time.Second
	otelExportTimeout = 5 * time.Second
	otelCloseTimeout  = 5 * time.Second
	otelReportEvery   = time.Minute
)

// otelWriter sends log records to an OTLP/gRPC collector. Writing never blocks the caller:
// records go into a bounded in-memory queue, and are dropped (and counted) when the queue
// is full or an export fails. Nothing touches the disk.
type otelWriter struct {
	queue      chan *logspb.LogRecord
	client     collogspb.LogsServiceClient
	conn       *grpc.ClientConn
	resource   *resourcepb.Resource
	headers    metadata.MD
	stack      *limitedExecutor
	dropped    uint64
	lastReport time.Time // only used by run
	done       chan struct{}
	stopped    chan struct{}
	closeOnce  sync.Once
	closeErr   error
}

func newOtelWriter(c LogConf) (Writer, error) {
	creds := credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12})
	if c.Otel.Insecure {
		creds = insecure.NewCredentials()
	}

	// NewClient does not connect yet, so a collector that is down does not stop the service.
	conn, err := grpc.NewClient(c.Otel.Endpoint, grpc.WithTransportCredentials(creds),
		grpc.WithDefaultCallOptions(grpc.UseCompressor(gzip.Name)))
	if err != nil {
		return nil, err
	}

	name := c.ServiceName
	if len(name) == 0 {
		// logx.SetUp(c.Log) called directly, before ServiceConf filled the name in.
		name = filepath.Base(os.Args[0])
	}

	w := &otelWriter{
		queue:  make(chan *logspb.LogRecord, otelQueueSize),
		client: collogspb.NewLogsServiceClient(conn),
		conn:   conn,
		resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{
			{Key: "service.name", Value: stringValue(name)},
			{Key: "host.name", Value: stringValue(sysx.Hostname())},
		}},
		headers: metadata.New(c.Otel.Headers),
		stack:   newLimitedExecutor(c.StackCooldownMillis),
		done:    make(chan struct{}),
		stopped: make(chan struct{}),
	}
	go w.run()

	return w, nil
}

func (w *otelWriter) Alert(v any) {
	w.write(levelAlert, logspb.SeverityNumber_SEVERITY_NUMBER_ERROR, v, nil)
}

func (w *otelWriter) Close() error {
	w.closeOnce.Do(func() {
		close(w.done)
		<-w.stopped
		w.closeErr = w.conn.Close()
	})

	return w.closeErr
}

func (w *otelWriter) Debug(v any, fields ...LogField) {
	w.write(levelDebug, logspb.SeverityNumber_SEVERITY_NUMBER_DEBUG, v, fields)
}

func (w *otelWriter) Error(v any, fields ...LogField) {
	w.write(levelError, logspb.SeverityNumber_SEVERITY_NUMBER_ERROR, v, fields)
}

func (w *otelWriter) Info(v any, fields ...LogField) {
	w.write(levelInfo, logspb.SeverityNumber_SEVERITY_NUMBER_INFO, v, fields)
}

func (w *otelWriter) Severe(v any) {
	w.write(levelFatal, logspb.SeverityNumber_SEVERITY_NUMBER_FATAL, v, nil)
}

func (w *otelWriter) Slow(v any, fields ...LogField) {
	w.write(levelSlow, logspb.SeverityNumber_SEVERITY_NUMBER_WARN, v, fields)
}

func (w *otelWriter) Stack(v any) {
	w.stack.logOrDiscard(func() {
		w.write(levelError, logspb.SeverityNumber_SEVERITY_NUMBER_ERROR, v, nil)
	})
}

func (w *otelWriter) Stat(v any, fields ...LogField) {
	w.write(levelStat, logspb.SeverityNumber_SEVERITY_NUMBER_INFO, v, fields)
}

func (w *otelWriter) write(level string, severity logspb.SeverityNumber, val any, fields []LogField) {
	val, fields = prepareContent(val, fields) // truncates and masks Sensitive content, like output

	now := uint64(time.Now().UnixNano())
	r := &logspb.LogRecord{
		TimeUnixNano:         now,
		ObservedTimeUnixNano: now,
		SeverityNumber:       severity,
		SeverityText:         level,
		Body:                 anyValue(val),
		Attributes:           make([]*commonpb.KeyValue, 0, len(fields)),
	}
	for _, f := range fields {
		// WithContext adds trace/span as hex fields; as ids they link the log to its trace.
		switch f.Key {
		case traceKey:
			if id := hexID(f.Value, 16); id != nil {
				r.TraceId = id
				continue
			}
		case spanKey:
			if id := hexID(f.Value, 8); id != nil {
				r.SpanId = id
				continue
			}
		}
		// mask before processing types, as output does: a Sensitive value may also be a Stringer.
		r.Attributes = append(r.Attributes, &commonpb.KeyValue{
			Key:   f.Key,
			Value: anyValue(processFieldValue(maskSensitive(f.Value))),
		})
	}

	select {
	case w.queue <- r:
	default:
		atomic.AddUint64(&w.dropped, 1)
	}
}

func (w *otelWriter) run() {
	defer close(w.stopped)

	ticker := time.NewTicker(otelFlushInterval)
	defer ticker.Stop()

	batch := make([]*logspb.LogRecord, 0, otelBatchSize)
	for {
		select {
		case r := <-w.queue:
			if batch = append(batch, r); len(batch) >= otelBatchSize {
				w.export(context.Background(), batch)
				batch = batch[:0]
			}
		case <-ticker.C:
			if len(batch) > 0 {
				w.export(context.Background(), batch)
				batch = batch[:0]
			}
		case <-w.done:
			w.drain(batch)
			return
		}
	}
}

// drain sends what is still queued at Close, giving up after otelCloseTimeout
// so a collector that is down does not hold the shutdown.
func (w *otelWriter) drain(batch []*logspb.LogRecord) {
	ctx, cancel := context.WithTimeout(context.Background(), otelCloseTimeout)
	defer cancel()

	for ctx.Err() == nil {
		select {
		case r := <-w.queue:
			if batch = append(batch, r); len(batch) >= otelBatchSize {
				w.export(ctx, batch)
				batch = batch[:0]
			}
		default:
			if len(batch) > 0 {
				w.export(ctx, batch)
			}
			return
		}
	}
}

// export is synchronous, so the caller may reuse batch once it returns.
func (w *otelWriter) export(ctx context.Context, batch []*logspb.LogRecord) {
	ctx, cancel := context.WithTimeout(ctx, otelExportTimeout)
	defer cancel()
	if len(w.headers) > 0 {
		ctx = metadata.NewOutgoingContext(ctx, w.headers)
	}

	resp, err := w.client.Export(ctx, &collogspb.ExportLogsServiceRequest{
		ResourceLogs: []*logspb.ResourceLogs{{
			Resource:  w.resource,
			ScopeLogs: []*logspb.ScopeLogs{{LogRecords: batch}},
		}},
	})
	if err != nil {
		atomic.AddUint64(&w.dropped, uint64(len(batch)))
	} else if n := resp.GetPartialSuccess().GetRejectedLogRecords(); n > 0 {
		atomic.AddUint64(&w.dropped, uint64(n))
	}

	w.report(err)
}

// report prints the lost-record count to stderr at most once a minute.
// Not through logx: the report would come back into this queue.
func (w *otelWriter) report(err error) {
	if time.Since(w.lastReport) < otelReportEvery {
		return
	}

	if n := atomic.SwapUint64(&w.dropped, 0); n > 0 {
		w.lastReport = time.Now()
		fmt.Fprintf(os.Stderr, "logx: otel: dropped %d log records (queue full or export failed), last export error: %v\n",
			n, err)
	}
}

func anyValue(v any) *commonpb.AnyValue {
	switch vv := v.(type) {
	case string:
		return stringValue(vv)
	case bool:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_BoolValue{BoolValue: vv}}
	case int:
		return intValue(int64(vv))
	case int32:
		return intValue(int64(vv))
	case int64:
		return intValue(vv)
	case uint32:
		return intValue(int64(vv))
	case float64:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_DoubleValue{DoubleValue: vv}}
	case error:
		return stringValue(encodeError(vv))
	case fmt.Stringer:
		return stringValue(encodeStringer(vv))
	default:
		// structs, maps, slices (Infov, Field with an object): the same JSON the console prints.
		if b, err := marshalJson(vv); err == nil {
			return stringValue(string(b))
		}
		return stringValue(fmt.Sprint(vv))
	}
}

func intValue(v int64) *commonpb.AnyValue {
	return &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: v}}
}

func stringValue(v string) *commonpb.AnyValue {
	return &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}}
}

// hexID decodes a trace (16 bytes) or span (8 bytes) id; nil when v is not one.
func hexID(v any, size int) []byte {
	s, ok := v.(string)
	if !ok || len(s) != size*2 {
		return nil
	}

	id, err := hex.DecodeString(s)
	if err != nil {
		return nil
	}

	return id
}
