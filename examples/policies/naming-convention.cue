// naming-convention.cue — Consistent resource identity.
//
// Requires every AWS metadata name to end in an explicit environment suffix.
// Resource keys remain local template identifiers and are not constrained.
//
// Suggested scope: global. See examples/policies/README.md for registration.

resources: [_]: metadata: name: =~"^[a-z][a-z0-9-]{1,52}-(dev|staging|prod)$"
