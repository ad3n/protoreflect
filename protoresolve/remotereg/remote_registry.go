package remotereg

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/ad3n/protoreflect/v2/protoresolve"
)

const defaultBaseURL = "type.googleapis.com"

const (
	defaultURLScheme = "https://"
	cachedURLKeySize = 256
)

// Registry is a registry of types that are registered by remote URL.
// A Registry can be configured with a TypeFetcher, which can be used
// to dynamically retrieve message definitions.
//
// It differs from a protoresolve.Registry in that it only exposes a subset of
// the Resolver interface, focused on messages and enums, which are types which
// may be resolved by downloading schemas from a remote source.
//
// This registry is intended to help resolve message type URLs in
// google.protobuf.Any messages.
type Registry struct {
	// A value that can retrieve type definitions at runtime. If non-nil,
	// this will be used to resolve types for URLs that have not been
	// explicitly registered.
	TypeFetcher TypeFetcher
	// The final fallback for resolving types. If a type URL has not been
	// explicitly registered and cannot be resolved by TypeFetcher (or
	// TypeFetcher is unset/nil), then Fallback will be used to resolve
	// the type by name.
	//
	// Fallback is also used to resolve custom options found in type
	// definitions returned from TypeFetcher.
	//
	// If not specified or nil, protoregistry.GlobalFiles will be used as
	// the fallback. To prevent any fallback from being used, set this to
	// an empty resolver, such as a new, empty Registry or
	// protoregistry.Files.
	Fallback protoresolve.DescriptorResolver
	// The maximum number of types that may be reachable from a type that is
	// resolved using TypeFetcher. This includes the requested type, the types
	// referenced by its fields, the types referenced by their fields, and so
	// on. It includes types that are fetched as well as types that were
	// already known. If resolving a type would exceed this limit, an error is
	// returned.
	//
	// The type definitions that are fetched are controlled by the server
	// that provides them. So this limit prevents a malicious server from
	// serving an endless chain of type references, which would cause the
	// registry to keep fetching types without end. Each type that is fetched
	// may require a network call, so a lower limit can detect such a server
	// sooner.
	//
	// If not specified or not positive, a default of 1500 is used. Even very
	// large schemas rarely have more than about 1000 types reachable from a
	// single type.
	MaxReachableTypes int

	// A function that provides the base URL for a given package. When types
	// are registered without a URL or looked up by name, this base URL is
	// used to construct a full type URL.
	//
	// If it returns the empty string for a package, it is called again with
	// the package's parent, and so on. When a type is looked up by name, its
	// package is not known, so the function is first called with the name of
	// the type's parent, which may be an enclosing message instead of a
	// package.
	//
	// If not specified or nil, or if it returns the empty string, the
	// DefaultBaseURL will be applied.
	PackageBaseURLMapper func(packageName protoreflect.FullName) string
	typeCache            map[string]protoreflect.Descriptor
	typeURLs             map[protoreflect.FullName]string
	descProtos           map[protoreflect.Descriptor]proto.Message
	pkgBaseURLs          map[protoreflect.FullName]string
	// The default base URL to apply when registering types without a URL and
	// when looking up types by name. The message name is prefixed with the
	// base URL to form a full type URL.
	//
	// If not specified or empty, a default of "type.googleapis.com" will be
	// used.
	//
	// If present, the PackageBaseURLMapper will be consulted first before
	// applying this default.
	DefaultBaseURL string

	mu             sync.RWMutex
	syntheticFiles map[string]struct{}
	// Used to synthesize file names when source context information is insufficient
	// when converting google.protobuf.Type, google.protobuf.Enum, and google.protobuf.Api
	// to descriptors.
	fileCounter atomic.Int32
}

var _ protoresolve.MessageResolver = (*Registry)(nil)

// URLForType computes the type URL for the given descriptor. If the
// given type has been explicitly registered or has been fetched by this
// registry (via configured TypeFetcher), this will return the URL that
// was associated with the type. Otherwise, this will compute a URL for
// the type. Computing the URL will first look at explicitly registered
// package base URLs, then the registry's PackageBaseURLMapper (if
// configured), and finally the registry's DefaultBaseURL (if configured).
func (r *Registry) URLForType(desc protoreflect.Descriptor) string {
	return r.urlForType(desc.FullName(), desc.ParentFile().Package())
}

func (r *Registry) urlForType(typeName, pkgName protoreflect.FullName) string {
	// Check known types and explicit package registrations first.
	if url := r.urlFromRegistrations(typeName, pkgName); url != "" {
		return url
	}
	// Then consult package mapper and default base URL.
	return r.baseURLWithoutRegistrations(pkgName) + "/" + string(typeName)
}

func (r *Registry) urlFromRegistrations(typeName, pkgName protoreflect.FullName) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	// See if we know this type.
	if url, ok := r.typeURLs[typeName]; ok {
		return url
	}
	// Next, look at explicit package registrations.
	if baseURL := r.baseURLFromRegistrationsLocked(pkgName); baseURL != "" {
		return baseURL + "/" + string(typeName)
	}
	return ""
}

// baseURLFromRegistrationsLocked returns the base URL registered for the given
// package or, if there is none, for its nearest ancestor that has one. It
// returns the empty string if neither the package nor any of its ancestors
// has a registered base URL.
func (r *Registry) baseURLFromRegistrationsLocked(pkgName protoreflect.FullName) string {
	for pkgName != "" {
		if baseURL, ok := r.pkgBaseURLs[pkgName]; ok {
			return baseURL
		}
		pkgName = pkgName.Parent()
	}
	return ""
}

func (r *Registry) baseURLWithoutRegistrations(pkgName protoreflect.FullName) string {
	if r.PackageBaseURLMapper != nil {
		for {
			if url := r.PackageBaseURLMapper(pkgName); url != "" {
				return url
			}
			if pkgName == "" {
				break
			}
			pkgName = pkgName.Parent()
		}
	}
	if r.DefaultBaseURL != "" {
		return r.DefaultBaseURL
	}
	return defaultBaseURL
}

// RegisterPackageBaseURL registers the given base URL to be used with elements
// in the given package and in all of its sub-packages (unless overridden via a
// separate call to RegisterPackageBaseURL for a particular sub-package).
//
// It returns the base URL that applied to the package before this call, and
// whether that base URL was registered by an earlier call to
// RegisterPackageBaseURL for the same package.
func (r *Registry) RegisterPackageBaseURL(pkgName protoreflect.FullName, baseURL string) (string, bool) {
	baseURL = ensureScheme(baseURL)
	r.mu.Lock()
	previous, previouslyRegistered := r.pkgBaseURLs[pkgName]
	if !previouslyRegistered {
		previous = r.baseURLFromRegistrationsLocked(pkgName)
	}
	r.initMapsLocked()
	r.pkgBaseURLs[pkgName] = baseURL
	r.mu.Unlock()
	if previous == "" {
		// This may call PackageBaseURLMapper, so we don't hold the lock.
		previous = r.baseURLWithoutRegistrations(pkgName)
	}
	return previous, previouslyRegistered
}

// baseURL returns the base URL for the given package. The caller must not
// hold r.mu.
func (r *Registry) baseURL(pkgName protoreflect.FullName) string {
	r.mu.RLock()
	baseURL := r.baseURLFromRegistrationsLocked(pkgName)
	r.mu.RUnlock()
	if baseURL != "" {
		return baseURL
	}
	return r.baseURLWithoutRegistrations(pkgName)
}

// RegisterMessage registers the given message type. The URL that corresponds to the given
// type will be computed via URLForType. Also see RegisterMessageWithURL.
func (r *Registry) RegisterMessage(md protoreflect.MessageDescriptor) error {
	return r.RegisterMessageWithURL(md, r.URLForType(md))
}

// RegisterEnum registers the given enum type. The URL that corresponds to the given
// type will be computed via URLForType. Also see RegisterEnumWithURL.
func (r *Registry) RegisterEnum(ed protoreflect.EnumDescriptor) error {
	return r.RegisterEnumWithURL(ed, r.URLForType(ed))
}

// RegisterMessageWithURL registers the given message type with the given URL.
func (r *Registry) RegisterMessageWithURL(md protoreflect.MessageDescriptor, url string) error {
	return r.registerWithURL(md, "message", url)
}

// RegisterEnumWithURL registers the given enum type with the given URL.
func (r *Registry) RegisterEnumWithURL(ed protoreflect.EnumDescriptor, url string) error {
	return r.registerWithURL(ed, "enum", url)
}

// registerWithURL registers the given message or enum descriptor with the
// given URL. The descKind is used in error messages.
func (r *Registry) registerWithURL(desc protoreflect.Descriptor, descKind, url string) error {
	url = ensureScheme(url)
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.checkTypeLocked(desc, descKind, url); err != nil {
		return err
	}
	r.initMapsLocked()
	r.typeURLs[desc.FullName()] = url
	r.typeCache[url] = desc
	return nil
}

// initMapsLocked lazily allocates the registry's maps. The caller must hold
// r.mu for writing.
func (r *Registry) initMapsLocked() {
	if r.typeURLs == nil {
		r.typeURLs = map[protoreflect.FullName]string{}
	}

	if r.typeCache == nil {
		r.typeCache = map[string]protoreflect.Descriptor{}
	}

	if r.descProtos == nil {
		r.descProtos = map[protoreflect.Descriptor]proto.Message{}
	}

	if r.pkgBaseURLs == nil {
		r.pkgBaseURLs = map[protoreflect.FullName]string{}
	}
}

func (r *Registry) maxReachableTypes() int {
	if r.MaxReachableTypes <= 0 {
		return defaultMaxReachableTypes
	}
	return r.MaxReachableTypes
}

func (r *Registry) checkTypeLocked(desc protoreflect.Descriptor, descKind string, url string) error {
	if _, alreadyRegistered := r.typeURLs[desc.FullName()]; alreadyRegistered {
		return fmt.Errorf("%s type %s already registered", descKind, desc.FullName())
	}
	if _, alreadyRegistered := r.typeCache[url]; alreadyRegistered {
		return fmt.Errorf("type for %s already registered", url)
	}
	return nil
}

// RegisterTypesInFile registers all message and enum types present in the given file.
// The base URL used for all types will be computed based on explicit base URL
// registrations, then the registry's PackageBaseURLMapper (if present), and finally
// the registry's DefaultBaseURL.
func (r *Registry) RegisterTypesInFile(fd protoreflect.FileDescriptor) error {
	return r.RegisterTypesInFileWithBaseURL(fd, r.baseURL(fd.Package()))
}

// RegisterTypesInFileWithBaseURL registers all message and enum types present in the
// given file. The given base URL is used to construct the URLs for all types.
func (r *Registry) RegisterTypesInFileWithBaseURL(fd protoreflect.FileDescriptor, baseURL string) error {
	baseURL = ensureScheme(baseURL)
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.checkTypesInContainerLocked(fd, baseURL); err != nil {
		return err
	}
	r.registerTypesInContainerLocked(fd, baseURL)
	return nil
}

func (r *Registry) checkTypesInContainerLocked(container protoresolve.TypeContainer, baseURL string) error {
	msgs := container.Messages()
	for i, length := 0, msgs.Len(); i < length; i++ {
		md := msgs.Get(i)
		url := baseURL + "/" + string(md.FullName())
		if err := r.checkTypeLocked(md, "message", url); err != nil {
			return err
		}
		if err := r.checkTypesInContainerLocked(md, baseURL); err != nil {
			return err
		}
	}
	enums := container.Enums()
	for i, length := 0, enums.Len(); i < length; i++ {
		ed := enums.Get(i)
		url := baseURL + "/" + string(ed.FullName())
		if err := r.checkTypeLocked(ed, "enum", url); err != nil {
			return err
		}
	}
	return nil
}

func (r *Registry) registerTypesInContainerLocked(container protoresolve.TypeContainer, baseURL string) {
	r.initMapsLocked()
	msgs := container.Messages()
	for i, length := 0, msgs.Len(); i < length; i++ {
		md := msgs.Get(i)
		url := baseURL + "/" + string(md.FullName())
		r.typeURLs[md.FullName()] = url
		r.typeCache[url] = md
		r.registerTypesInContainerLocked(md, baseURL)
	}
	enums := container.Enums()
	for i, length := 0, enums.Len(); i < length; i++ {
		ed := enums.Get(i)
		url := baseURL + "/" + string(ed.FullName())
		r.typeURLs[ed.FullName()] = url
		r.typeCache[url] = ed
	}
}

// FindMessageByName has the same signature as the method of the same name
// in the Resolver interface.
//
// But since finding a type definition may involve retrieving data via a
// TypeFetcher, it is recommended to use FindMessageByNameContext instead.
// Calling this version will implicitly use [context.Background]().
func (r *Registry) FindMessageByName(name protoreflect.FullName) (protoreflect.MessageDescriptor, error) {
	return r.FindMessageByNameContext(context.Background(), name)
}

// FindEnumByName has the same signature as the method of the same name
// in the Resolver interface.
//
// But since finding a type definition may involve retrieving data via a
// TypeFetcher, it is recommended to use FindEnumByNameContext instead.
// Calling this version will implicitly use [context.Background]().
func (r *Registry) FindEnumByName(name protoreflect.FullName) (protoreflect.EnumDescriptor, error) {
	return r.FindEnumByNameContext(context.Background(), name)
}

// FindMessageByNameContext finds a type definition for a message with
// the given name. This function computes a URL for the given type using
// the logic described in URLForType and then delegates to
// FindMessageByURLContext.
func (r *Registry) FindMessageByNameContext(ctx context.Context, name protoreflect.FullName) (protoreflect.MessageDescriptor, error) {
	// We don't actually know the package for the given name, so we assume it is name.Parent().
	return r.FindMessageByURLContext(ctx, r.urlForType(name, name.Parent()))
}

// FindEnumByNameContext finds a type definition for an enum with the
// given name. This function computes a URL for the given type using
// the logic described in URLForType and then delegates to
// FindEnumByURLContext.
func (r *Registry) FindEnumByNameContext(ctx context.Context, name protoreflect.FullName) (protoreflect.EnumDescriptor, error) {
	// We don't actually know the package for the given name, so we assume it is name.Parent().
	return r.FindEnumByURLContext(ctx, r.urlForType(name, name.Parent()))
}

// FindMessageByURL has the same signature as the method of the same name
// in the protoresolve.MessageResolver interface.
//
// But since finding a type definition may involve retrieving data via a
// TypeFetcher, it is recommended to use FindMessageByURLContext instead.
// Calling this version will implicitly use [context.Background]().
func (r *Registry) FindMessageByURL(url string) (protoreflect.MessageDescriptor, error) {
	return r.FindMessageByURLContext(context.Background(), url)
}

// FindMessageByURLContext finds a type definition for a message with
// the given type URL. This method first examines explicitly registered
// message types (via RegisterMessage and RegisterMessageWithURL) and
// types already downloaded via the TypeFetcher. It will then use the
// TypeFetcher, if present, to try to download a type definition. And
// if fails to produce a result, the registry's Fallback is queried.
func (r *Registry) FindMessageByURLContext(ctx context.Context, url string) (protoreflect.MessageDescriptor, error) {
	desc, err := r.findTypeByURL(ctx, url, false)
	if err != nil {
		return nil, err
	}
	md, ok := desc.(protoreflect.MessageDescriptor)
	if !ok {
		return nil, protoresolve.NewUnexpectedTypeError(protoresolve.DescriptorKindMessage, desc, url)
	}
	return md, nil
}

// FindEnumByURL has a signature that is consistent with that of
// FindMessageByURL and is present for symmetry.
//
// But since finding a type definition may involve retrieving data via a
// TypeFetcher, it is recommended to use FindEnumByURLContext instead.
// Calling this version will implicitly use [context.Background]().
func (r *Registry) FindEnumByURL(url string) (protoreflect.EnumDescriptor, error) {
	return r.FindEnumByURLContext(context.Background(), url)
}

// FindEnumByURLContext finds a type definition for an enum with the
// given type URL. This method first examines explicitly registered
// enum types (via RegisterEnum and RegisterEnumWithURL) and types
// already downloaded via the TypeFetcher. It will then use the
// TypeFetcher, if present, to try to download a type definition. And
// if fails to produce a result, the registry's Fallback is queried.
func (r *Registry) FindEnumByURLContext(ctx context.Context, url string) (protoreflect.EnumDescriptor, error) {
	desc, err := r.findTypeByURL(ctx, url, true)
	if err != nil {
		return nil, err
	}
	ed, ok := desc.(protoreflect.EnumDescriptor)
	if !ok {
		return nil, protoresolve.NewUnexpectedTypeError(protoresolve.DescriptorKindEnum, desc, url)
	}
	return ed, nil
}

func (r *Registry) findTypeByURL(ctx context.Context, url string, isEnum bool) (protoreflect.Descriptor, error) {
	if !strings.Contains(url, "://") {
		if len(url) <= cachedURLKeySize-len(defaultURLScheme) {
			if d := r.cachedTypeWithoutScheme(url); d != nil {
				return d, nil
			}

			return r.findUncachedTypeByURL(ctx, defaultURLScheme+url, isEnum)
		}

		url = defaultURLScheme + url
	}

	r.mu.RLock()
	d := r.typeCache[url]
	r.mu.RUnlock()
	if d != nil {
		return d, nil
	}

	return r.findUncachedTypeByURL(ctx, url, isEnum)
}

func (r *Registry) cachedTypeWithoutScheme(url string) protoreflect.Descriptor {
	var key [cachedURLKeySize]byte
	n := copy(key[:], defaultURLScheme)
	n += copy(key[n:], url)

	r.mu.RLock()
	d := r.typeCache[string(key[:n])]
	r.mu.RUnlock()
	return d
}

func (r *Registry) findUncachedTypeByURL(ctx context.Context, url string, isEnum bool) (protoreflect.Descriptor, error) {
	if r.TypeFetcher != nil {
		en, err := r.fetchTypeForURL(ctx, url, isEnum)
		if err == nil || !errors.Is(err, protoregistry.NotFound) {
			return en, err
		}
	}
	fb := r.Fallback
	if fb == nil {
		fb = protoregistry.GlobalFiles
	}
	return fb.FindDescriptorByName(protoresolve.TypeNameFromURL(url))
}

func (r *Registry) fetchTypeForURL(ctx context.Context, url string, isEnum bool) (protoreflect.Descriptor, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	cc := acquireConvertContext(r, r.TypeFetcher)
	err := cc.addType(ctx, url, isEnum)
	defer cc.release()

	if err != nil {
		return nil, err
	}

	return r.resolveURLFromConvertContext(cc, url)
}

func (r *Registry) findMessageTypesByURL(ctx context.Context, urls []string) (map[string]protoreflect.MessageDescriptor, error) {
	ret := make(map[string]protoreflect.MessageDescriptor, len(urls))
	var unresolved []string
	err := func() error {
		r.mu.RLock()
		defer r.mu.RUnlock()
		for _, u := range urls {
			u = ensureScheme(u)
			cached := r.typeCache[u]
			if cached != nil {
				if md, ok := cached.(protoreflect.MessageDescriptor); ok {
					ret[u] = md
				} else {
					return fmt.Errorf("type for URL %v is the wrong type: wanted message, got enum", u)
				}
			} else {
				ret[u] = nil
				unresolved = append(unresolved, u)
			}
		}
		return nil
	}()
	if err != nil {
		return nil, err
	}

	if len(unresolved) == 0 {
		return ret, nil
	}

	cc := acquireConvertContext(r, r.TypeFetcher)
	for _, u := range unresolved {
		if err := cc.addType(ctx, u, false); err != nil {
			cc.release()
			return nil, err
		}
	}
	defer cc.release()

	var wrongURL string
	var wrongType protoreflect.Descriptor
	err = r.recordConvertedTypes(cc, func(u string, d protoreflect.Descriptor) {
		if _, ok := ret[u]; !ok {
			return
		}

		if md, ok := d.(protoreflect.MessageDescriptor); ok {
			ret[u] = md
			return
		}

		if wrongType == nil {
			wrongURL = u
			wrongType = d
		}
	})
	if err != nil {
		return nil, err
	}

	if wrongType != nil {
		return nil, fmt.Errorf("type for URL %v is the wrong type: wanted message, got %s", wrongURL, protoresolve.KindOf(wrongType))
	}

	return ret, nil
}

func (r *Registry) resolveURLFromConvertContext(cc *convertContext, url string) (protoreflect.Descriptor, error) {
	var resolved protoreflect.Descriptor
	err := r.recordConvertedTypes(cc, func(u string, d protoreflect.Descriptor) {
		if u == url {
			resolved = d
		}
	})
	if err != nil {
		return nil, err
	}

	if resolved == nil {
		return nil, protoregistry.NotFound
	}

	return resolved, nil
}

func (r *Registry) recordConvertedTypes(cc *convertContext, record func(string, protoreflect.Descriptor)) error {
	files, err := cc.toFileDescriptors()
	if err != nil {
		return err
	}

	protoOracle := protoresolve.NewProtoOracle(files)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.initMapsLocked()
	for fileName, file := range cc.files {
		if file.synthetic {
			if r.syntheticFiles == nil {
				r.syntheticFiles = map[string]struct{}{}
			}

			r.syntheticFiles[fileName] = struct{}{}
		}
	}

	for typeURL := range cc.typeLocations {
		if existing := r.typeCache[typeURL]; existing != nil {
			record(typeURL, existing)
			continue
		}

		d := cc.fallbackTypes[typeURL]
		if d == nil {
			d, err = files.FindDescriptorByName(protoresolve.TypeNameFromURL(typeURL))
			if err != nil {
				return fmt.Errorf("converted files do not include type for URL %s: %v", typeURL, err)
			}
		}

		r.typeURLs[d.FullName()] = typeURL
		r.typeCache[typeURL] = d
		if dProto, err := protoOracle.ProtoFromDescriptor(d); err == nil {
			r.descProtos[d] = dProto
		}

		record(typeURL, d)
	}

	return nil
}

func (r *Registry) AsTypeResolver() *RemoteTypeResolver {
	return (*RemoteTypeResolver)(r)
}

// AsDescriptorConverter returns a view of this registry as a DescriptorConverter.
// The returned value may be used to convert type and service definitions from the
// descriptor representations to the google.protobuf.Type, google.protobuf.Enum, and
// google.protobuf.Service representations, and vice versa.
func (r *Registry) AsDescriptorConverter() *DescriptorConverter {
	return (*DescriptorConverter)(r)
}

func ensureScheme(url string) string {
	found := strings.Contains(url, "://")
	if !found {
		return defaultURLScheme + url
	}
	return url
}
