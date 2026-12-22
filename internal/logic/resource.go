// Package logic holds Gortexa's sample business logic: an in-memory
// ResourceService used to exercise the framework end-to-end (gRPC, gateway,
// MCP). Real services would back this with internal/storage.
package logic

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"slices"
	"sync"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	apperr "github.com/yshengliao/gortexa/apperr"
	resourcev1 "github.com/yshengliao/gortexa/gen/resource/v1"
)

// clone returns a deep copy so callers (and concurrent readers) never share a
// pointer with the live store. This is the store's mutation-isolation boundary
// and is intentionally kept despite the per-call copy cost (see
// BenchmarkResourceClone); removing it would let a caller mutate stored state.
func clone(r *resourcev1.Resource) *resourcev1.Resource {
	return proto.Clone(r).(*resourcev1.Resource)
}

// ResourceService is an in-memory implementation of resource.v1.ResourceService.
type ResourceService struct {
	resourcev1.UnimplementedResourceServiceServer
	mu    sync.RWMutex
	store map[string]*resourcev1.Resource
	now   func() *timestamppb.Timestamp
}

// NewResourceService returns an empty in-memory service.
func NewResourceService() *ResourceService {
	return &ResourceService{
		store: make(map[string]*resourcev1.Resource),
		now:   timestamppb.Now,
	}
}

func newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// defaultPageSize bounds a ListResources page when the caller does not set one.
const defaultPageSize = 50

// CreateResource stores a new resource, assigning an id and timestamp.
func (s *ResourceService) CreateResource(_ context.Context, req *resourcev1.CreateResourceRequest) (*resourcev1.Resource, error) {
	if req.GetResource() == nil {
		return nil, apperr.New(apperr.CatInvalidArgument, "resource is required")
	}
	r := req.GetResource()
	out := &resourcev1.Resource{
		Id:        newID(),
		Name:      r.GetName(),
		Owner:     r.GetOwner(),
		Status:    r.GetStatus(),
		CreatedAt: s.now(),
	}
	if out.Status == resourcev1.Status_STATUS_UNSPECIFIED {
		out.Status = resourcev1.Status_STATUS_ACTIVE
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.store[out.Id] = out
	// Clone under the lock: a concurrent UpdateResource mutates the stored
	// message in place, so cloning after releasing the lock would race.
	return clone(out), nil
}

// GetResource returns a resource by id.
func (s *ResourceService) GetResource(_ context.Context, req *resourcev1.GetResourceRequest) (*resourcev1.Resource, error) {
	if req.GetId() == "" {
		return nil, apperr.New(apperr.CatInvalidArgument, "resource.id is required")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	r, ok := s.store[req.GetId()]
	if !ok {
		return nil, apperr.New(apperr.CatNotFound, "resource not found")
	}
	// Clone under the read lock; UpdateResource mutates the stored message in
	// place under the write lock, so an unlocked clone would be a data race.
	return clone(r), nil
}

// ListResources returns resources, optionally filtered by owner, with paging.
// Results are ordered by id; page_token is the id of the last item on the
// previous page (results resume strictly after it).
func (s *ResourceService) ListResources(_ context.Context, req *resourcev1.ListResourcesRequest) (*resourcev1.ListResourcesResponse, error) {
	size := int(req.GetPageSize())
	if size <= 0 {
		size = defaultPageSize
	}
	s.mu.RLock()
	// For a complete snapshot, avoid the ID buffer and sort the independent
	// copies after unlocking so that writers need not wait for the sort.
	if size >= len(s.store) && req.GetPageToken() == "" && req.GetOwner() == "" {
		page := make([]*resourcev1.Resource, 0, len(s.store))
		for _, row := range s.store {
			page = append(page, clone(row))
		}
		s.mu.RUnlock()
		slices.SortFunc(page, func(a, b *resourcev1.Resource) int { return cmp.Compare(a.GetId(), b.GetId()) })
		return &resourcev1.ListResourcesResponse{Resources: page}, nil
	}
	defer s.mu.RUnlock()

	// Keep only the smallest page of IDs after the cursor. Compact at two
	// pages so we neither sort the whole store nor copy off-page messages.
	token := req.GetPageToken()
	size = min(size, len(s.store))
	ids := make([]string, 0, min(len(s.store), 2*size))
	var cutoff string
	for id, r := range s.store {
		if id <= token || (cutoff != "" && id >= cutoff) || (req.GetOwner() != "" && r.GetOwner() != req.GetOwner()) {
			continue
		}
		ids = append(ids, id)
		if len(ids) == 2*size {
			slices.Sort(ids)
			ids = ids[:size]
			cutoff = ids[size-1]
		}
	}
	slices.Sort(ids)
	more := cutoff != "" || len(ids) > size
	ids = ids[:min(size, len(ids))]
	page := make([]*resourcev1.Resource, len(ids))
	for i, id := range ids {
		page[i] = clone(s.store[id])
	}
	resp := &resourcev1.ListResourcesResponse{Resources: page}
	if more {
		resp.NextPageToken = ids[len(ids)-1]
	}
	return resp, nil
}

// UpdateResource applies a partial update (PATCH): only fields present in the
// request replace the stored values, so omitting a field leaves it untouched.
func (s *ResourceService) UpdateResource(_ context.Context, req *resourcev1.UpdateResourceRequest) (*resourcev1.Resource, error) {
	if req.GetId() == "" {
		return nil, apperr.New(apperr.CatInvalidArgument, "resource.id is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	existing, ok := s.store[req.GetId()]
	if !ok {
		return nil, apperr.New(apperr.CatNotFound, "resource not found")
	}
	if req.Name != nil {
		existing.Name = req.GetName()
	}
	if req.Owner != nil {
		existing.Owner = req.GetOwner()
	}
	if req.Status != nil {
		existing.Status = req.GetStatus()
	}
	return clone(existing), nil
}

// DeleteResource removes a resource by id.
func (s *ResourceService) DeleteResource(_ context.Context, req *resourcev1.DeleteResourceRequest) (*emptypb.Empty, error) {
	if req.GetId() == "" {
		return nil, apperr.New(apperr.CatInvalidArgument, "resource.id is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.store[req.GetId()]; !ok {
		return nil, apperr.New(apperr.CatNotFound, "resource not found")
	}
	delete(s.store, req.GetId())
	return &emptypb.Empty{}, nil
}
