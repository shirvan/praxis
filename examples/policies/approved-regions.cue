// approved-regions.cue — Regional data-residency boundary.
//
// Restricts any resource that declares spec.region to the approved regions.
// The optional field constraint is deliberate: global AWS resources without a
// region field remain valid, while regional resource kinds are constrained.
//
// Suggested scope: global. See examples/policies/README.md for registration.

resources: [_]: spec: region?: =~"^(us-east-1|us-west-2)$"
