package server

import (
	"context"
	"crypto/subtle"

	collogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	_ "google.golang.org/grpc/encoding/gzip" // exporters compress with gzip when asked to
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/gmaique/prtab/internal/otlp"
)

// NewGRPC returns an OTLP/gRPC server backed by the same ingestion path as HTTP.
func NewGRPC(s *Server) *grpc.Server {
	server := grpc.NewServer(
		grpc.MaxRecvMsgSize(maxBody),
		grpc.UnaryInterceptor(bearerInterceptor(s.IngestToken())),
	)
	collogs.RegisterLogsServiceServer(server, &logsService{server: s})
	colmetrics.RegisterMetricsServiceServer(server, &metricsService{})
	coltrace.RegisterTraceServiceServer(server, &traceService{})
	return server
}

func bearerInterceptor(token string) grpc.UnaryServerInterceptor {
	want := []byte("Bearer " + token)
	return func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if token == "" {
			return handler(ctx, req)
		}
		md, _ := metadata.FromIncomingContext(ctx)
		for _, got := range md.Get("authorization") {
			if subtle.ConstantTimeCompare([]byte(got), want) == 1 {
				return handler(ctx, req)
			}
		}
		return nil, status.Error(codes.Unauthenticated, "unauthorized")
	}
}

type logsService struct {
	collogs.UnimplementedLogsServiceServer
	server *Server
}

func (l *logsService) Export(_ context.Context, req *collogs.ExportLogsServiceRequest) (*collogs.ExportLogsServiceResponse, error) {
	if err := l.server.Ingest(otlp.FromRequest(req)); err != nil {
		return nil, status.Error(codes.Unavailable, "storage unavailable")
	}
	return &collogs.ExportLogsServiceResponse{}, nil
}

type metricsService struct {
	colmetrics.UnimplementedMetricsServiceServer
}

func (metricsService) Export(context.Context, *colmetrics.ExportMetricsServiceRequest) (*colmetrics.ExportMetricsServiceResponse, error) {
	return &colmetrics.ExportMetricsServiceResponse{}, nil
}

type traceService struct {
	coltrace.UnimplementedTraceServiceServer
}

func (traceService) Export(context.Context, *coltrace.ExportTraceServiceRequest) (*coltrace.ExportTraceServiceResponse, error) {
	return &coltrace.ExportTraceServiceResponse{}, nil
}
