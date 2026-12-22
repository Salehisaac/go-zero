package logx

import (
	"context"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	"google.golang.org/grpc"
)

type fakeLogsServer struct {
	collogspb.UnimplementedLogsServiceServer
	got chan *collogspb.ExportLogsServiceRequest
}

func (s *fakeLogsServer) Export(_ context.Context, r *collogspb.ExportLogsServiceRequest) (
	*collogspb.ExportLogsServiceResponse, error) {
	s.got <- r
	return &collogspb.ExportLogsServiceResponse{}, nil
}

func TestOtelWriter(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	assert.NoError(t, err)
	srv := grpc.NewServer()
	fake := &fakeLogsServer{got: make(chan *collogspb.ExportLogsServiceRequest, 10)}
	collogspb.RegisterLogsServiceServer(srv, fake)
	go srv.Serve(lis)
	defer srv.Stop()

	w, err := newOtelWriter(LogConf{
		ServiceName: "svc",
		Otel:        &OtelConf{Endpoint: lis.Addr().String(), Insecure: true},
	})
	assert.NoError(t, err)

	w.Info("hello", Field(traceKey, "0102030405060708090a0b0c0d0e0f10"),
		Field(spanKey, "0102030405060708"), Field("uid", 7))
	w.Severe("boom")
	w.Info(otelSecret("password"), Field("token", otelSecret("token")))
	assert.NoError(t, w.Close()) // Close drains the queue

	req := <-fake.got
	rl := req.ResourceLogs[0]
	assert.Equal(t, "service.name", rl.Resource.Attributes[0].Key)
	assert.Equal(t, "svc", rl.Resource.Attributes[0].Value.GetStringValue())

	recs := rl.ScopeLogs[0].LogRecords
	assert.Len(t, recs, 3)
	assert.Equal(t, "hello", recs[0].Body.GetStringValue())
	assert.Equal(t, logspb.SeverityNumber_SEVERITY_NUMBER_INFO, recs[0].SeverityNumber)
	assert.Len(t, recs[0].TraceId, 16)
	assert.Len(t, recs[0].SpanId, 8)
	assert.Len(t, recs[0].Attributes, 1) // trace/span became ids, not attributes
	assert.Equal(t, int64(7), recs[0].Attributes[0].Value.GetIntValue())
	assert.Equal(t, logspb.SeverityNumber_SEVERITY_NUMBER_FATAL, recs[1].SeverityNumber)

	// Sensitive values leave the process only in masked form, as body and as attribute.
	assert.Equal(t, "***", recs[2].Body.GetStringValue())
	assert.Equal(t, "token", recs[2].Attributes[0].Key)
	assert.Equal(t, "***", recs[2].Attributes[0].Value.GetStringValue())
}

type otelSecret string

func (otelSecret) MaskSensitive() any { return "***" }
