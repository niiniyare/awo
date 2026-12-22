Don't write a new design. Review the existing one at
docs/design/platform-composition.md against this repo.

First application: Finance, starting with the accounting invoice
(submit, approval, ledger posting, attachments, history, overdue notice).

Corrections to your summary (verify each):
- Audit can be disabled by feature.unified_audit.enabled.
- attachment, mail and notification are blank-imported but never call def.Register.
- Check whether anything calls the platform/registry activation service.
- examples/expense is a working business module; include it.
- EntityDefinition is an interface; SystemDefinition is the struct.

Then report:
1. Every claim in the design about the current code that is wrong or out
   of date here, with file:line.
2. What blocks phase 0 and phase 1, with the files each would change.
3. Whether controls, contributions and consumers fit runtime/pipeline.go
   and api/service, or what would have to change.
4. Whether examples/expense could prove phase 1 before Finance exists.
5. Anything simpler that meets the same requirements.

Read only: no code changes, branches, commits or pushes.
State the commit you read and any uncommitted changes.
