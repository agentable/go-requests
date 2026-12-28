# Contributing to go-requests

Start with the request a caller makes. Show what they expected and what
happened during [inspection, delivery, or response handling](../SPECS/00-overview.md).

## Report an issue

Check for an existing issue first. Include the Go and module versions, a small
reproduction, and the observed status or error class. Prefer a local HTTP
server like the one in the [fetch example](../examples/fetch-post/main.go).
Remove credentials, private URLs, headers, cookies, payloads, and personal
data from reproductions and logs.

## Prepare a change

1. Work on a branch in your fork. Follow the [repository guide](../Agents.md)
   to locate the contract and tests for the affected request path.
2. Reproduce the issue with a local fixture. Check caller-visible behavior,
   including cancellation, retries, and body ownership where relevant.
3. Keep the public API small. Choose clear names, document the observable
   result, and update [usage examples](../README.md) when behavior changes.

## Run checks

Run the focused test first, then choose checks from the repository root.

| Scope | Commands |
| --- | --- |
| Root client | `task test` and `task lint` |
| Shared contracts or extensions | `task test:all` and `task lint:all` |
| Full verification including extensions | `task verify:all` |

Check `go env GOWORK` when testing local changes across modules. With
`GOWORK=off`, extensions use the root version declared in each `go.mod`.
The all-module tests tidy dependencies and full verification formats code.
Review the diff before committing.

Open a focused pull request from your fork. Link related issues, explain the
caller-visible result, and list the checks you ran. Keep review comments
specific and respectful.
