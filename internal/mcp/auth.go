package mcp

import (
	"strings"

	"github.com/waygate-ai/waygate/internal/config"
)

const resourceURIPrefix = "waygate://"

// PrefixName returns the canonical namespaced identifier "<namespace>__<name>"
// using only characters permitted by Gemini, OpenAI, Claude, and Antigravity
// function-calling schemas (^[a-zA-Z0-9_-]{1,64}$).
func PrefixName(namespace, name string) string {
	return namespace + "__" + strings.ReplaceAll(name, ".", "_")
}

// ParseNamespacedName splits "<namespace>__<name>" or legacy "<namespace>.<name>"
// into its namespace and upstream-local name.
func ParseNamespacedName(full string) (namespace, localName string, ok bool) {
	if ns, local, found := strings.Cut(full, "__"); found && ns != "" && local != "" {
		return ns, local, true
	}
	if ns, local, found := strings.Cut(full, "."); found && ns != "" && local != "" {
		return ns, local, true
	}
	return "", "", false
}

// PrefixResourceURI wraps an upstream resource URI in a Waygate namespace URI:
// "waygate://<namespace>/<original_uri>".
func PrefixResourceURI(namespace, uri string) string {
	return resourceURIPrefix + namespace + "/" + uri
}

// ParseResourceURI extracts the namespace and original upstream URI from a
// Waygate-prefixed resource URI.
func ParseResourceURI(full string) (namespace, origURI string, ok bool) {
	if !strings.HasPrefix(full, resourceURIPrefix) {
		return "", "", false
	}
	rest := strings.TrimPrefix(full, resourceURIPrefix)
	ns, orig, found := strings.Cut(rest, "/")
	if !found || ns == "" || orig == "" {
		return "", "", false
	}
	return ns, orig, true
}

// NamespaceAllowed checks whether vk (nil = open/unauthenticated mode) is
// permitted to access namespace.
func NamespaceAllowed(vk *config.VirtualKey, namespace string) bool {
	if vk == nil {
		return true
	}
	return vk.AllowsNamespace(namespace)
}

// ToolAllowed checks whether vk (nil = open mode) may call the upstream tool
// localName in namespace. Names are compared in their client-facing form, so
// "ns.tool", "ns__tool" and upstream names containing dots all match the
// same allowed_tools entry.
func ToolAllowed(vk *config.VirtualKey, namespace, localName string) bool {
	if vk == nil {
		return true
	}
	return vk.AllowsNamespace(namespace) && vk.AllowsTool(namespace, strings.ReplaceAll(localName, ".", "_"))
}

// WholeNamespaceAllowed checks whether vk (nil = open mode) may use everything
// in namespace, including resources and prompts, which allowed_tools cannot
// name individually.
func WholeNamespaceAllowed(vk *config.VirtualKey, namespace string) bool {
	if vk == nil {
		return true
	}
	return vk.AllowsNamespace(namespace) && vk.AllowsWholeNamespace(namespace)
}
