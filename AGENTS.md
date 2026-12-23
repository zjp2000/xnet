# Testing Policy

Kind E2E tests are expensive and time-consuming. Avoid unnecessary or repeated E2E executions.

## During Development

- Prefer targeted unit tests for affected packages.
- Use compilation checks and static analysis when appropriate.
- Run relevant integration tests when necessary.
- Do not run kind E2E after every individual change.
- Do not run kind E2E after completing each implementation phase.
- Do not use kind E2E as the default debugging method.

## Final Validation

- Complete all related implementation changes before running E2E.
- Run the full unit test suite after implementation.
- Run kind E2E only when changes affect runtime networking behavior, deployment, or the E2E framework itself.
- Prefer targeted E2E scenarios when supported.
- For a single task, normally run kind E2E at most once after all implementation work is complete.

## E2E Failure Handling

- Inspect logs, test artifacts, and failure details first.
- Identify the root cause before retrying.
- Prefer smaller, targeted tests to verify fixes.
- Consolidate related fixes before rerunning E2E.
- Avoid blind retries and repeated full-suite executions.
- Additional E2E runs are allowed when necessary to verify a fix or when explicitly requested by the user.

## Changes That Normally Do Not Require E2E

- Documentation changes.
- Comment and formatting changes.
- Logging and error message improvements.
- Unit test additions.
- Behavior-preserving refactoring with adequate test coverage.

## Reporting

- Report which tests were executed and their results.
- If E2E was skipped, briefly explain why.
- Never claim that unexecuted tests passed.
