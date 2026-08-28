// template-capacity.cue — Bounds for one scalable application template.
//
// Demonstrates a template-scoped policy that constrains input variables rather
// than individual resource fields. The named template must declare and use
// these variables.
//
// Suggested scope: template. See examples/policies/README.md for registration.

variables: {
	instanceCount: int & >=2 & <=10
	instanceType:  "t3.small" | "t3.medium" | "t3.large"
}
