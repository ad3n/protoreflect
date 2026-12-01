package remotereg

import (
	"context"
	"errors"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/typepb"
)

func TestResolutionPreservesFetcherInputs(t *testing.T) {
	root := &typepb.Type{Name: "bench.Root", Fields: []*typepb.Field{{Name: "child", Number: 1, Kind: typepb.Field_TYPE_MESSAGE, Cardinality: typepb.Field_CARDINALITY_OPTIONAL, TypeUrl: "https://example.com/bench.Child"}}}
	child := &typepb.Type{Name: "bench.Child", Fields: []*typepb.Field{{Name: "parent", Number: 1, Kind: typepb.Field_TYPE_MESSAGE, Cardinality: typepb.Field_CARDINALITY_OPTIONAL, TypeUrl: "https://example.com/bench.Root"}}}
	wantRoot, wantChild := proto.Clone(root), proto.Clone(child)
	reg := &Registry{TypeFetcher: TypeFetcherFunc(func(_ context.Context, url string, _ bool) (proto.Message, error) {
		if url == "https://example.com/bench.Root" {
			return root, nil
		}

		return child, nil
	})}
	first, err := reg.FindMessageByURL("https://example.com/bench.Root")
	if err != nil {
		t.Fatal(err)
	}

	second, err := reg.FindMessageByURL("https://example.com/bench.Root")
	if err != nil || first != second {
		t.Fatalf("cached descriptor changed: %v", err)
	}

	if !proto.Equal(root, wantRoot) || !proto.Equal(child, wantChild) {
		t.Fatal("resolution mutated fetcher-owned messages")
	}
}

func TestDependencyFreeConversionCancellation(t *testing.T) {
	for _, fields := range [][]*typepb.Field{nil, {{Name: "value", Number: 1, Kind: typepb.Field_TYPE_STRING, Cardinality: typepb.Field_CARDINALITY_OPTIONAL}}} {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		dc := &DescriptorConverter{}
		_, err := dc.ToMessageDescriptor(ctx, &typepb.Type{Name: "bench.Message", Fields: fields})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled dependency-free conversion returned %v", err)
		}
	}
}

func TestCanceledResolutionSkipsFetcher(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	reg := &Registry{TypeFetcher: TypeFetcherFunc(func(context.Context, string, bool) (proto.Message, error) {
		t.Fatal("fetch called with canceled context")
		return nil, nil
	})}
	if _, err := reg.FindMessageByURLContext(ctx, "https://example.com/bench.Message"); err != context.Canceled {
		t.Fatalf("canceled resolution returned %v", err)
	}
}

func TestResolutionStateIsolatedAcrossRegistries(t *testing.T) {
	const rootURL = "https://example.com/bench.Root"
	const childURL = "https://example.com/bench.Child"
	fetchErr := errors.New("dependency fetch failed")
	broken := &Registry{TypeFetcher: TypeFetcherFunc(func(_ context.Context, url string, _ bool) (proto.Message, error) {
		if url == childURL {
			return nil, fetchErr
		}

		return &typepb.Type{Name: "bench.Root", Fields: []*typepb.Field{{
			Name: "child", Number: 1, Kind: typepb.Field_TYPE_MESSAGE,
			Cardinality: typepb.Field_CARDINALITY_OPTIONAL, TypeUrl: childURL,
		}}}, nil
	})}
	if _, err := broken.FindMessageByURL(rootURL); !errors.Is(err, fetchErr) {
		t.Fatalf("broken resolution returned %v", err)
	}

	for _, name := range []string{"first", "second"} {
		reg := &Registry{TypeFetcher: TypeFetcherFunc(func(context.Context, string, bool) (proto.Message, error) {
			return &typepb.Type{Name: "bench.Root", Fields: []*typepb.Field{{
				Name: name, Number: 1, Kind: typepb.Field_TYPE_STRING,
				Cardinality: typepb.Field_CARDINALITY_OPTIONAL,
			}}}, nil
		})}
		desc, err := reg.FindMessageByURL(rootURL)
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() {
			if fields := desc.Fields(); fields.Len() != 1 || fields.Get(0).Name() != protoreflect.Name(name) {
				t.Errorf("resolved %s with unexpected fields %v", name, fields)
			}
		})
	}
}

func TestCachedResolutionWithoutSchemeDoesNotAllocate(t *testing.T) {
	const url = "type.googleapis.com/bench.Message"
	reg := &Registry{TypeFetcher: TypeFetcherFunc(func(context.Context, string, bool) (proto.Message, error) {
		return &typepb.Type{Name: "bench.Message"}, nil
	})}
	want, err := reg.FindMessageByURL("https://" + url)
	if err != nil {
		t.Fatal(err)
	}

	allocs := testing.AllocsPerRun(100, func() {
		got, err := reg.FindMessageByURL(url)
		if err != nil || got != want {
			t.Fatalf("cached lookup returned %v, %v", got, err)
		}
	})
	if allocs != 0 {
		t.Fatalf("cached lookup allocated %v times per call", allocs)
	}
}

func TestCachedResolutionWithoutSchemeKeyBoundaries(t *testing.T) {
	const suffix = "/bench.Message"
	for _, size := range []int{cachedURLKeySize - len(defaultURLScheme) - 1, cachedURLKeySize - len(defaultURLScheme), cachedURLKeySize - len(defaultURLScheme) + 1} {
		url := strings.Repeat("a", size-len(suffix)) + suffix
		reg := &Registry{TypeFetcher: TypeFetcherFunc(func(_ context.Context, got string, _ bool) (proto.Message, error) {
			if got != "https://"+url {
				t.Fatalf("fetch URL = %q, want %q", got, "https://"+url)
			}

			return &typepb.Type{Name: "bench.Message"}, nil
		})}
		first, err := reg.FindMessageByURL(url)
		if err != nil {
			t.Fatal(err)
		}

		for _, lookup := range []string{url, "https://" + url} {
			got, err := reg.FindMessageByURL(lookup)
			if err != nil || got != first {
				t.Fatalf("lookup %q returned %v, %v", lookup, got, err)
			}
		}
	}
}
