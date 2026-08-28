// required-tags.cue — Cloud ownership and cost-allocation tags.
//
// Requires concrete owner, environment, and costCenter tags on every resource
// in the target template. Some Praxis resource kinds do not expose AWS tags;
// use this as a template-scoped policy only when every resource in that named
// template has spec.tags in its schema.
//
// Suggested scope: template. See examples/policies/README.md for registration.

resources: [_]: spec: tags: {
	owner:       string & !=""
	environment: "dev" | "staging" | "prod"
	costCenter:  string & =~"^CC-[0-9]{4}$"
}
