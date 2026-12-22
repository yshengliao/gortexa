package logic

import (
	"fmt"
	"slices"
	"testing"

	"google.golang.org/protobuf/types/known/timestamppb"

	resourcev1 "github.com/yshengliao/gortexa/gen/resource/v1"
)

// Keep the data and cursor identical across runs, including the filtered case.
func pageStore(n int) *ResourceService {
	s := NewResourceService()
	for i := range n {
		id := fmt.Sprintf("%08d", i)
		s.store[id] = &resourcev1.Resource{Id: id, Name: "item", Owner: fmt.Sprintf("owner-%d", i%10), CreatedAt: timestamppb.Now()}
	}
	return s
}

func BenchmarkListResources(b *testing.B) {
	for _, tc := range []struct {
		name         string
		n            int
		token, owner string
	}{
		{"Small", 100, "", ""},
		{"First", 10000, "", ""},
		{"Late", 10000, "00009899", ""},
		{"Filtered", 10000, "", "owner-3"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			s := pageStore(tc.n)
			req := &resourcev1.ListResourcesRequest{PageSize: 50, PageToken: tc.token, Owner: tc.owner}
			ctx := b.Context()
			b.ReportAllocs()
			for b.Loop() {
				page, err := s.ListResources(ctx, req)
				if err != nil || len(page.GetResources()) != 50 || page.GetNextPageToken() == "" {
					b.Fatalf("unexpected page: %v", err)
				}
			}
		})
	}
}

func BenchmarkFullPage(b *testing.B) {
	s := pageStore(10000)
	req := &resourcev1.ListResourcesRequest{PageSize: 10000}
	b.ReportAllocs()
	for b.Loop() {
		page, err := s.ListResources(b.Context(), req)
		if err != nil || len(page.GetResources()) != 10000 || page.GetNextPageToken() != "" {
			b.Fatalf("unexpected full page: %v", err)
		}
	}
}

// Each worker writes once every ten operations to the same on-page resource.
func BenchmarkPageWithUpdates(b *testing.B) {
	s := pageStore(10000)
	read := &resourcev1.ListResourcesRequest{PageSize: 50}
	write := &resourcev1.UpdateResourceRequest{Id: "00000001", Name: new("updated")}
	ctx := b.Context()
	b.SetParallelism(2)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for i := 0; pb.Next(); i++ {
			if i%10 == 9 {
				if _, err := s.UpdateResource(ctx, write); err != nil {
					b.Error(err)
					return
				}
				continue
			}
			page, err := s.ListResources(ctx, read)
			if err != nil || len(page.GetResources()) != 50 || page.GetResources()[1].GetId() != write.GetId() {
				b.Errorf("unexpected mixed read: %v", err)
				return
			}
		}
	})
}

func TestListResourcesMatchesSortedSnapshot(t *testing.T) {
	s := pageStore(401)
	for _, owner := range []string{"", "owner-3", "missing"} {
		for _, size := range []int32{0, 1, 2, 17, 50, 200, 201, 401, 1000, 1<<31 - 1} {
			for _, token := range []string{"", "00000000", "00000005x", "00000300", "00000399", "00000400", "z"} {
				want := make([]string, 0)
				for id, row := range s.store {
					if id > token && (owner == "" || row.GetOwner() == owner) {
						want = append(want, id)
					}
				}
				slices.Sort(want)
				limit := int(size)
				if limit == 0 {
					limit = 50
				}
				next := ""
				if len(want) > limit {
					want = want[:limit]
					next = want[limit-1]
				}
				got, err := s.ListResources(t.Context(), &resourcev1.ListResourcesRequest{Owner: owner, PageToken: token, PageSize: size})
				if err != nil || len(got.GetResources()) != len(want) || got.GetNextPageToken() != next {
					t.Fatalf("owner %q, size %d, token %q: got %d/%q (%v), want %d/%q", owner, size, token, len(got.GetResources()), got.GetNextPageToken(), err, len(want), next)
				}
				for i, r := range got.GetResources() {
					if r.GetId() != want[i] || r == s.store[want[i]] || r.GetCreatedAt() == s.store[want[i]].GetCreatedAt() {
						t.Fatalf("row %d out of order or shared", i)
					}
				}
			}
		}
	}
}
