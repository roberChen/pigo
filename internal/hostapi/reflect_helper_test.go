package hostapi

import "reflect"

// reflectNew returns a pointer to a new zero value of typ. It is the small
// reflection helper shared by the schema/golden tests so they can decode into
// DTOs looked up by name without importing reflect at every call site.
func reflectNew(typ reflect.Type) reflect.Value {
	return reflect.New(typ)
}
