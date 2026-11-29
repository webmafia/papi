package oas

// Webhook is the shared internal document model. S is the schema type; the type
// parameter keeps this package independent of the public OpenAPI package.
type Webhook[S any] struct {
	Name          string
	Id            string
	Description   string
	RequestBody   S
	SuccessStatus int
	TokenHeader   string
	Security      string
}
