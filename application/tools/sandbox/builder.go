package sandbox

import (
	"github.com/google/jsonschema-go/jsonschema"

	"github.com/teran/mcp-sandbox/application/tools/def"
	"github.com/teran/mcp-sandbox/application/tools/registry"
)

// builder wires a Service into the concrete tool handlers. A new builder is
// created per wiring so every tool closes over the same service.
type builder struct {
	svc Service
	// loggingEnabled reports whether server logging is on (i.e. LOG_LEVEL was
	// set). It is injected from the composition root (A05/N66); logDeprecation
	// never reads the environment directly.
	loggingEnabled bool
}

// Option configures a sandbox tool builder.
type Option func(*builder)

// WithLoggingEnabled controls whether the sandbox tools emit deprecation
// notices (e.g. for legacy driver+options profiles). It is derived from the
// server's logging enablement at the composition root (L02) and defaults to
// false (logging disabled ⇒ no deprecation notices).
func WithLoggingEnabled(v bool) Option {
	return func(b *builder) { b.loggingEnabled = v }
}

// tool assembles a ToolDef with the given annotations, schemas, redaction
// contract and handler.
func (b builder) tool(
	name, title, desc, instructions string,
	ann def.Annotations,
	in, out *jsonschema.Schema,
	redact []def.RedactionField,
	h def.ToolHandler,
) *def.ToolDef {
	return &def.ToolDef{
		Name:              name,
		Title:             title,
		Description:       desc,
		Instructions:      instructions,
		Annotations:       ann,
		InputSchema:       in,
		OutputSchema:      out,
		RedactionContract: redact,
		Handler:           h,
	}
}

// All returns every sandbox tool definition, ordered read → write → delete
// (S03). Options (e.g. WithLoggingEnabled) are applied to the builder before the
// tool definitions are assembled.
func All(svc Service, opts ...Option) []*def.ToolDef {
	b := builder{svc: svc}
	for _, o := range opts {
		o(&b)
	}

	return []*def.ToolDef{
		sandboxListDef(b),
		sandboxInfoDef(b),
		sandboxStatsDef(b),
		sandboxCreateDef(b),
		sandboxExecDef(b),
		sandboxDestroyDef(b),
		sandboxDestroyAllDef(b),
	}
}

// Register registers every sandbox tool into the given registry.
func Register(reg *registry.Registry, svc Service, opts ...Option) error {
	for _, t := range All(svc, opts...) {
		if err := reg.Register(t); err != nil {
			return err
		}
	}

	return nil
}
