package logic

import (
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/timestamppb"

	apperr "github.com/yshengliao/gortexa/apperr"
	resourcev1 "github.com/yshengliao/gortexa/gen/resource/v1"
)

func TestResourceService(t *testing.T) {
	ctx := t.Context()
	create := func(t *testing.T, s *ResourceService, name, owner string) *resourcev1.Resource {
		t.Helper()
		got, err := s.CreateResource(ctx, &resourcev1.CreateResourceRequest{Resource: &resourcev1.Resource{Name: name, Owner: owner}})
		if err != nil {
			t.Fatal(err)
		}
		if got.GetId() == "" {
			t.Fatal("empty id")
		}
		return got
	}
	t.Run("CreateResource", func(t *testing.T) {
		s := NewResourceService()
		now := timestamppb.New(time.Now())
		s.now = func() *timestamppb.Timestamp { return now }
		got := create(t, s, "Test Resource", "user1")
		want := &resourcev1.Resource{Id: got.GetId(), Name: "Test Resource", Owner: "user1", Status: resourcev1.Status_STATUS_ACTIVE, CreatedAt: now}
		if diff := cmp.Diff(want, got, protocmp.Transform()); diff != "" {
			t.Errorf("CreateResource (-want +got):\n%s", diff)
		}
		if got, err := s.CreateResource(ctx, &resourcev1.CreateResourceRequest{}); got != nil || !apperr.Is(err, apperr.CatInvalidArgument) {
			t.Errorf("missing resource: %v, %v", got, err)
		}
	})

	t.Run("GetResource", func(t *testing.T) {
		s := NewResourceService()
		res1 := create(t, s, "R1", "owner1")
		got, err := s.GetResource(ctx, &resourcev1.GetResourceRequest{Id: res1.GetId()})
		if err != nil {
			t.Fatalf("GetResource failed: %v", err)
		}
		if diff := cmp.Diff(res1, got, protocmp.Transform()); diff != "" {
			t.Errorf("GetResource mismatch (-want +got):\n%s", diff)
		}

		if got, err := s.GetResource(ctx, &resourcev1.GetResourceRequest{Id: "nonexistent"}); got != nil || !apperr.Is(err, apperr.CatNotFound) {
			t.Errorf("unknown id: %v, %v", got, err)
		}
		for _, req := range []*resourcev1.GetResourceRequest{nil, {}} {
			if got, err := s.GetResource(ctx, req); got != nil || !apperr.Is(err, apperr.CatInvalidArgument) {
				t.Errorf("missing id: %v, %v", got, err)
			}
		}
	})

	t.Run("ListResources", func(t *testing.T) {
		s := NewResourceService()
		res1 := create(t, s, "R1", "owner1")
		create(t, s, "R2", "owner2")
		// All
		res, err := s.ListResources(ctx, &resourcev1.ListResourcesRequest{})
		if err != nil {
			t.Fatalf("ListResources failed: %v", err)
		}
		if len(res.Resources) != 2 {
			t.Errorf("ListResources returned wrong number of resources: got %d, want 2", len(res.Resources))
		}

		// By owner
		resOwner1, err := s.ListResources(ctx, &resourcev1.ListResourcesRequest{Owner: "owner1"})
		if err != nil {
			t.Fatalf("ListResources failed: %v", err)
		}
		if len(resOwner1.Resources) != 1 {
			t.Fatalf("ListResources returned wrong number of resources for owner1: got %d, want 1", len(resOwner1.Resources))
		}
		if diff := cmp.Diff(res1, resOwner1.Resources[0], protocmp.Transform()); diff != "" {
			t.Errorf("ListResources mismatch (-want +got):\n%s", diff)
		}
	})

	t.Run("UpdateResource", func(t *testing.T) {
		s := NewResourceService()
		res1 := create(t, s, "R1", "owner1")
		req := &resourcev1.UpdateResourceRequest{
			Id:     res1.GetId(),
			Name:   new("R1 Updated"),
			Owner:  new("owner1"),
			Status: resourcev1.Status_STATUS_ARCHIVED.Enum(),
		}
		updated, err := s.UpdateResource(ctx, req)
		if err != nil {
			t.Fatalf("UpdateResource failed: %v", err)
		}
		if updated.GetName() != "R1 Updated" {
			t.Errorf("UpdateResource name mismatch: got %v", updated.GetName())
		}
		if updated.GetStatus() != resourcev1.Status_STATUS_ARCHIVED {
			t.Errorf("UpdateResource status mismatch: got %v", updated.GetStatus())
		}

		// Missing ID
		_, err = s.UpdateResource(ctx, &resourcev1.UpdateResourceRequest{})
		if err == nil {
			t.Errorf("UpdateResource with empty ID should return error")
		}

		// Not found
		_, err = s.UpdateResource(ctx, &resourcev1.UpdateResourceRequest{Id: "nonexistent"})
		if err == nil {
			t.Errorf("UpdateResource with nonexistent ID should return error")
		}
	})

	t.Run("DeleteResource", func(t *testing.T) {
		s := NewResourceService()
		res2 := create(t, s, "R2", "owner2")
		_, err := s.DeleteResource(ctx, &resourcev1.DeleteResourceRequest{Id: res2.GetId()})
		if err != nil {
			t.Fatalf("DeleteResource failed: %v", err)
		}

		if got, err := s.DeleteResource(ctx, nil); got != nil || !apperr.Is(err, apperr.CatInvalidArgument) {
			t.Errorf("missing id: %v, %v", got, err)
		}
		// Verify deletion
		if got, err := s.GetResource(ctx, &resourcev1.GetResourceRequest{Id: res2.GetId()}); got != nil || !apperr.Is(err, apperr.CatNotFound) {
			t.Errorf("get deleted: %v, %v", got, err)
		}

		// Not found
		if got, err := s.DeleteResource(ctx, &resourcev1.DeleteResourceRequest{Id: "nonexistent"}); got != nil || !apperr.Is(err, apperr.CatNotFound) {
			t.Errorf("delete unknown: %v, %v", got, err)
		}
	})
}
