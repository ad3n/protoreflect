package remotereg

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/sourcecontextpb"
	"google.golang.org/protobuf/types/known/typepb"
)

func BenchmarkRemoteResolution(b *testing.B) {
	for _, count := range []int{1, 64, 256} {
		b.Run(fmt.Sprintf("types_%d", count), func(b *testing.B) {
			types := make(map[string]*typepb.Type, count)
			for i := range count {
				name := fmt.Sprintf("bench.Message%d", i)
				msg := &typepb.Type{Name: name, SourceContext: &sourcecontextpb.SourceContext{FileName: "bench.proto"}}
				if i+1 < count {
					msg.Fields = []*typepb.Field{{Name: "child", Number: 1, Kind: typepb.Field_TYPE_MESSAGE, Cardinality: typepb.Field_CARDINALITY_OPTIONAL, TypeUrl: fmt.Sprintf("https://example.com/bench.Message%d", i+1)}}
				}

				types["https://example.com/"+name] = msg
			}

			fetcher := TypeFetcherFunc(func(_ context.Context, url string, _ bool) (proto.Message, error) {
				return types[url], nil
			})
			b.ReportAllocs()
			for b.Loop() {
				reg := &Registry{TypeFetcher: fetcher}
				if _, err := reg.FindMessageByURL("https://example.com/bench.Message0"); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkRemoteResolutionCached(b *testing.B) {
	const url = "https://example.com/bench.Message"
	msg := &typepb.Type{Name: "bench.Message"}
	reg := &Registry{TypeFetcher: TypeFetcherFunc(func(context.Context, string, bool) (proto.Message, error) {
		return msg, nil
	})}
	if _, err := reg.FindMessageByURL(url); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	for b.Loop() {
		if _, err := reg.FindMessageByURL(url); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRemoteResolutionCachedWithoutScheme(b *testing.B) {
	const url = "type.googleapis.com/bench.Message"
	msg := &typepb.Type{Name: "bench.Message"}
	reg := &Registry{TypeFetcher: TypeFetcherFunc(func(context.Context, string, bool) (proto.Message, error) {
		return msg, nil
	})}
	if _, err := reg.FindMessageByURL(url); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	for b.Loop() {
		if _, err := reg.FindMessageByURL(url); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRemoteResolutionCanceled(b *testing.B) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	reg := &Registry{TypeFetcher: TypeFetcherFunc(func(context.Context, string, bool) (proto.Message, error) {
		panic("fetch called with canceled context")
	})}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := reg.FindMessageByURLContext(ctx, "https://example.com/bench.Message"); !errors.Is(err, context.Canceled) {
			b.Fatal(err)
		}
	}
}

func BenchmarkRemoteResolutionBatch(b *testing.B) {
	for _, count := range []int{2, 64} {
		b.Run(fmt.Sprintf("types_%d", count), func(b *testing.B) {
			types := make(map[string]*typepb.Type, count)
			urls := make([]string, 0, count)
			source := &sourcecontextpb.SourceContext{FileName: "bench.proto"}
			for i := range count {
				name := fmt.Sprintf("bench.Message%d", i)
				url := "https://example.com/" + name
				urls = append(urls, url)
				types[url] = &typepb.Type{Name: name, SourceContext: source}
			}

			fetcher := TypeFetcherFunc(func(_ context.Context, url string, _ bool) (proto.Message, error) {
				return types[url], nil
			})
			ctx := context.Background()
			b.ReportAllocs()
			for b.Loop() {
				reg := &Registry{TypeFetcher: fetcher}
				if _, err := reg.findMessageTypesByURL(ctx, urls); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
