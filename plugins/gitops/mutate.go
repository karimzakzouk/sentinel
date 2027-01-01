package gitops

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/util/retry"
)

// retryPatch retries only conflicts from patch writes. The caller re-reads the
// object and rebuilds the patch before each attempt.
func retryPatch(ctx context.Context, attempt func() (bool, error)) error {
	retryable := false
	return retry.OnError(retry.DefaultBackoff, func(err error) bool {
		return retryable && apierrors.IsConflict(err)
	}, func() error {
		retryable = false
		if err := ctx.Err(); err != nil {
			return err
		}
		var err error
		retryable, err = attempt()
		return err
	})
}

func objectMetadata(obj map[string]any) (uid, resourceVersion string) {
	m, _ := obj["metadata"].(map[string]any)
	uid, _ = m["uid"].(string)
	resourceVersion, _ = m["resourceVersion"].(string)
	return uid, resourceVersion
}

func checkObjectUID(obj map[string]any, want, name string) error {
	uid, _ := objectMetadata(obj)
	if want != "" && uid != want {
		return fmt.Errorf("GitOps object %q was deleted and recreated; refusing to modify the replacement", name)
	}
	return nil
}

// conditionalMergePatch preserves the adapter's patch while making it conditional
// on the version from which the pre-pause snapshot was taken.
func conditionalMergePatch(obj, patch map[string]any) ([]byte, error) {
	out, _ := deepCopyAny(patch).(map[string]any)
	_, rv := objectMetadata(obj)
	if rv == "" {
		return json.Marshal(patch)
	}
	if out == nil {
		out = map[string]any{}
	}
	md, ok := out["metadata"].(map[string]any)
	if !ok {
		if _, exists := out["metadata"]; exists {
			return nil, fmt.Errorf("GitOps patch cannot replace metadata and remain conditional")
		}
		md = map[string]any{}
		out["metadata"] = md
	}
	md["resourceVersion"] = rv
	return json.Marshal(out)
}

func jsonPointer(path []string) string {
	var b strings.Builder
	for _, p := range path {
		b.WriteByte('/')
		b.WriteString(strings.ReplaceAll(strings.ReplaceAll(p, "~", "~0"), "/", "~1"))
	}
	return b.String()
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// exactRestorePatch replaces each recorded field as a whole, rather than merging
// with whatever value is currently present in that field.
func exactRestorePatch(obj, restore, shape map[string]any) ([]byte, error) {
	var ops []map[string]any
	_, rv := objectMetadata(obj)
	if rv != "" {
		ops = append(ops, map[string]any{"op": "add", "path": "/metadata/resourceVersion", "value": rv})
	}

	var created func(restore, shape map[string]any) map[string]any
	created = func(restore, shape map[string]any) map[string]any {
		out := map[string]any{}
		for k, v := range restore {
			if subShape, ok := shape[k].(map[string]any); ok {
				if sub, ok := v.(map[string]any); ok {
					out[k] = created(sub, subShape)
					continue
				}
			}
			if v != nil {
				out[k] = deepCopyAny(v)
			}
		}
		return out
	}

	var walk func(current, restore, shape map[string]any, path []string)
	walk = func(current, restore, shape map[string]any, path []string) {
		for _, k := range sortedKeys(restore) {
			v := restore[k]
			next := append(append([]string(nil), path...), k)
			ptr := jsonPointer(next)
			if subShape, ok := shape[k].(map[string]any); ok {
				if sub, ok := v.(map[string]any); ok {
					if cur, ok := current[k].(map[string]any); ok {
						walk(cur, sub, subShape, next)
					} else {
						ops = append(ops, map[string]any{"op": "add", "path": ptr, "value": created(sub, subShape)})
					}
					continue
				}
			}
			if v == nil {
				if _, exists := current[k]; exists {
					ops = append(ops, map[string]any{"op": "remove", "path": ptr})
				}
				continue
			}
			ops = append(ops, map[string]any{"op": "add", "path": ptr, "value": deepCopyAny(v)})
		}
	}
	walk(obj, restore, shape, nil)
	if len(ops) == 0 {
		return nil, nil
	}
	return json.Marshal(ops)
}
