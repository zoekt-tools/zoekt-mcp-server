// Package fakezoekt provides an in-memory Zoekt gRPC server for tests.
package fakezoekt

import (
	"context"
	"net"
	"sync"
	"testing"

	"github.com/sourcegraph/zoekt"
	webserverv1 "github.com/sourcegraph/zoekt/grpc/protos/zoekt/webserver/v1"
	"github.com/sourcegraph/zoekt/query"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

// Server decodes each request from protobuf as zoekt-webserver does, so a
// query that has no wire form fails here too. A nil OnSearch or OnList
// answers with an empty result.
type Server struct {
	webserverv1.UnimplementedWebserverServiceServer

	OnSearch func(q query.Q, opts *zoekt.SearchOptions) (*zoekt.SearchResult, error)
	OnList   func(q query.Q) (*zoekt.RepoList, error)

	mu       sync.Mutex
	searches []SearchRequest
	lists    []query.Q
}

// SearchRequest records the decoded query and options received by the test server.
type SearchRequest struct {
	Query query.Q
	Opts  *zoekt.SearchOptions
}

// Searches returns a copy of the recorded search requests.
func (s *Server) Searches() []SearchRequest {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]SearchRequest(nil), s.searches...)
}

// Lists returns a copy of the recorded repository-list queries.
func (s *Server) Lists() []query.Q {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]query.Q(nil), s.lists...)
}

// Requests returns the total number of search and repository-list requests.
func (s *Server) Requests() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return len(s.searches) + len(s.lists)
}

// Search decodes and records a request before invoking OnSearch.
func (s *Server) Search(_ context.Context, req *webserverv1.SearchRequest) (*webserverv1.SearchResponse, error) {
	q, err := query.QFromProto(req.GetQuery())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	opts := zoekt.SearchOptionsFromProto(req.GetOpts())

	s.mu.Lock()
	s.searches = append(s.searches, SearchRequest{Query: q, Opts: opts})
	answer := s.OnSearch
	s.mu.Unlock()

	if answer == nil {
		return (&zoekt.SearchResult{}).ToProto(), nil
	}

	res, err := answer(q, opts)
	if err != nil {
		return nil, err
	}

	return res.ToProto(), nil
}

// List decodes and records a request before invoking OnList.
func (s *Server) List(_ context.Context, req *webserverv1.ListRequest) (*webserverv1.ListResponse, error) {
	q, err := query.QFromProto(req.GetQuery())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	s.mu.Lock()
	s.lists = append(s.lists, q)
	answer := s.OnList
	s.mu.Unlock()

	if answer == nil {
		return (&zoekt.RepoList{}).ToProto(), nil
	}

	res, err := answer(q)
	if err != nil {
		return nil, err
	}

	return res.ToProto(), nil
}

// Dial connects to the in-memory test server and registers connection cleanup.
func Dial(tb testing.TB, s *Server) *grpc.ClientConn {
	tb.Helper()

	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()

	webserverv1.RegisterWebserverServiceServer(gs, s)
	go func() { _ = gs.Serve(lis) }()

	tb.Cleanup(gs.Stop)

	conn, err := grpc.NewClient("passthrough:///fakezoekt",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		tb.Fatal(err)
	}

	tb.Cleanup(func() { _ = conn.Close() })

	return conn
}
