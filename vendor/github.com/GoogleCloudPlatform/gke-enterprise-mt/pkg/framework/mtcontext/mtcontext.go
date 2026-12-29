// Package mtcontext provides context values for multitenancy.
package mtcontext

import (
	"context"
	"fmt"
)

type tenantUIDKeyType struct{}

// tenantUIDKey is the key for the tenant UID in the context.
var tenantUIDKey tenantUIDKeyType

// TenantUIDFromContext returns the tenant UID from the context.
// It returns nil if ctx is nil or if no non-empty tenant UID is set.
func TenantUIDFromContext(ctx context.Context) any {
	if ctx == nil {
		return nil
	}
	v, ok := ctx.Value(tenantUIDKey).(string)
	if !ok || v == "" {
		return nil
	}
	return fmt.Sprintf("tenant-uid:%s", v)
}

// ContextWithTenantUID returns a context with the tenant UID.
func ContextWithTenantUID(ctx context.Context, tenantUID string) context.Context {
	return context.WithValue(ctx, tenantUIDKey, tenantUID)
}
