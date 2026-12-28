# Awo Framework MVP

What the framework itself needs before you can say with confidence: **"Awo can build a basic business application."**

**Based on:** `niiniyare/awo` at commit `f9ef7d5` (28 December 2026, K1-3 document executor), where I ran everything below. I then read the next commit, `4ad6e4d` (version-aware batch delete), and included its effect without running it.
**Written:** 29 December 2026

This is about the framework, not the ERP. No finance product, no fuel station, no pilot company. A small ledger appears throughout because it is the **exam**: if Awo can build a correct ledger easily, it can build most basic business applications.

I did not plan from theory. I wrote a ledger on today's code, ran it, and recorded where it stopped. Section 2 has the results.

| Label | Meaning |
|---|---|
| **Works** | I ran it |
| **Broken** | It exists and gives a wrong result |
| **Missing** | Not built |
| **Later** | Deliberately outside this MVP |

Code marked *target* is a proposal and does not compile today.

## Contents

1. [The goal](#1-the-goal)
2. [The ledger trial: where Awo stops today](#2-the-ledger-trial-where-awo-stops-today)
3. [Kernel](#3-kernel)
4. [Compiler](#4-compiler)
5. [Schema and migrations](#5-schema-and-migrations)
6. [Runtime](#6-runtime)
7. [Reports](#7-reports)
8. [Platform entities](#8-platform-entities)
9. [API](#9-api)
10. [UI layouts](#10-ui-layouts)
11. [Application shell and CLI](#11-application-shell-and-cli)
12. [Code generation](#12-code-generation)
13. [Testing and the public surface](#13-testing-and-the-public-surface)
14. [Delivery plan](#14-delivery-plan)
15. [What you can claim at the end](#15-what-you-can-claim-at-the-end)
16. [Decisions](#16-decisions)
- [Appendix A: the ledger that runs today](#appendix-a-the-ledger-that-runs-today)
- [Appendix B: the ledger we want](#appendix-b-the-ledger-we-want)
- [Appendix C: defects to fix](#appendix-c-defects-to-fix)

---

## 1. The goal

### 1.1 Definition

> A developer who has never opened Awo's source can build a ledger **in their own repository**, using only Awo's public packages and commands. It has working screens, an API, permissions, history and a report. They write no SQL for tables, no front-end code, and change nothing inside Awo.

### 1.2 The exam

The MVP is done when all 20 pass in CI, against a ledger that lives **outside** the Awo repository.

| # | Check | Today |
|---|---|---|
| | **Build** | |
| 1 | A new project starts from one command and compiles | No |
| 2 | An entry declares that it has lines | No |
| 3 | Tables are generated and applied by commands | Yes |
| 4 | The whole app is started by a few lines of `main.go` | No |
| | **Correctness** | |
| 5 | Amounts read in a rule are exact | **No: they read as zero** |
| 6 | An entry and its lines save together, or not at all | No |
| 7 | An unbalanced entry is refused with a clear message | Yes, with a workaround |
| 8 | An entry posts once, even if the request is repeated | Yes |
| 9 | A posted entry cannot be edited | No |
| 10 | Lines of a posted entry cannot be added, changed or removed | No |
| 11 | A posted entry cannot be deleted | No |
| 12 | A reversal creates an equal and opposite entry | Yes |
| 13 | Two people editing the same draft: the second is told | Yes |
| | **Access** | |
| 14 | First company, administrator and roles are created by command | No |
| 15 | A clerk can draft but not post, in the screen and in the API | API only |
| 16 | A row policy hides rows it should hide | No |
| 17 | Another company sees nothing | Yes |
| | **Use** | |
| 18 | A person can create, edit, post and reverse in the browser | No |
| 19 | History shows who did what | No |
| 20 | A trial balance runs from a declared report | No |

**Six of twenty pass today**, counting check 7. The kernel is further along than that number suggests, because most of the failures are missing connections, not missing foundations.

### 1.3 Two applications, not one

A framework shaped by one example usually fits only that example. So the final gate is a **second small application with a different shape**, such as an equipment loan register: items, borrowers, loans with a due date, returns, an overdue list. It must need **no change to Awo**. If it does, fix the framework and try again.

### 1.4 In and out

| In | Later |
|---|---|
| Master records, documents with one level of lines | Nested lines, amendments |
| States, actions, rules, numbering | Approvals |
| Declared reports with filters and totals | Report builder, dashboards |
| Users, roles, permissions, row policies | Organisation scope, field-level permissions |
| Generated screens on amis | A new UI stack, theming |
| One application per binary | Per-company module activation |
| Events saved reliably, handled in-process | Temporal workers, per-consumer delivery |
| Local commands | Remote client, terminal UI |
| Rules inside one module | Modules joining each other's actions |

The last row needs care. Controls and contributions are central to your kernel design, and they are the **first thing after this MVP**. A ledger alone does not need them. The first business module that posts *to* the ledger does. Build them then, with two real modules to shape them.

## 2. The ledger trial: where Awo stops today

I wrote three entities (account, journal entry, journal line) and two actions (post, reverse): 143 lines at first. The full version is in Appendix A.

### 2.1 What went well

Your K1-3 executor carried the important part. With about 15 lines of declaration:

- `post` moved an entry from draft to posted, and refused to do it twice.
- Sending `status: posted` directly was refused, on create and on update.
- Repeating a request with the same key posted once.
- A stale version was refused.
- `reverse` created the opposite entry inside the same transaction.
- Every change was audited.

This is the hard part of a framework, and it works.

### 2.2 What stopped me, in the order I met it

**1. "An entry has lines" does not compile.**

```
[ERROR] : circular FK dependency: ledger_journal_entry → ledger_journal_line → ledger_journal_entry
```

The line has a foreign key to the entry. The entry declares a one-to-many relation back. The compiler counts both as foreign keys, but only the first is. Every parent and child pair will hit this.

**2. Money reads as zero inside a rule.** The most serious finding.

```go
line.GetDecimal("debit")   // returns 0 for a line of 1000.00, with no error
```

The database driver returns its own number type. `GetDecimal` expects a different one, fails quietly, and returns zero. An obvious rule such as "total debit must equal total credit" compares 0 with 0 and **passes for any entry**.

**3. An entry and its lines need separate requests.** Three calls for the simplest entry. If the third fails, half an entry remains.

**4. A posted entry is not protected.** After posting, all of these succeeded:

| Request | Result |
|---|---|
| Change the memo of the posted entry | `200` |
| Change a posted line's credit to 99,999 | `200` |
| Delete the posted entry's lines, then the entry | `204`, `204`, `204` |

The executor protects the *state field*, but not the *document in that state*.

**5. An account cannot be archived.** `Master` requires a state field, and only an action may change it. Nothing told me I had to declare an `archive` action, so the record is stuck as active.

**6. There is no way to run a trial balance.** The `report` package can write the SQL, but no route or runner uses it.

**7. A handler can create a record that is already posted.** My reversal relied on this. It is useful, but it bypasses the state rule silently, so it should be explicit.

**8. The ledger cannot start from its own repository.** Its definitions compile outside Awo. But the code that starts the server is about 500 lines inside `package main`, which nothing can import.

### 2.3 What this says

The gaps fall into five groups, and they are the plan: **correctness, documents with lines, screens, the application shell, and reports**.

## 3. Kernel

The kernel (`def`) is the language a developer writes in. Its job at MVP is to describe a basic business application completely, with nothing left to a workaround.

### 3.1 What exists

| Part | State |
|---|---|
| Fields: 17 types with rules | **Works** |
| Indexes, checks, permissions, hooks | **Works** |
| Profiles: seven kinds | Only Document and Master have any effect |
| Field roles: state, number, amount | State and number enforced; amount only declared |
| Transitions: `Kind`, `From`, `To` | **Works** |
| Row policy | **Broken**: never applied |
| Relations | **Broken** for parent and child |
| Lines, reports, module declaration | **Missing** |

### 3.2 Documents with lines

*Target:*

```go
Lines: []def.LineDef{{
	Name:    "lines",
	Target:  "ledger_journal_line",
	Parent:  "journal_entry_id",
	MinRows: 2,
}},
```

| Rule | Reason |
|---|---|
| Saved with the parent in one transaction | No half documents |
| Locked when the parent is locked | A posted line cannot change |
| The parent's version covers its lines | Two people cannot break the total together |
| Uses the parent's permissions; has no write route of its own | One way in |
| Exactly one level | Enough for ledgers, orders, invoices and claims |

### 3.3 What each profile guarantees

A profile should be a promise the framework keeps, not a label.

| Profile | Editable | Deletable | State |
|---|---|---|---|
| **Document** | Only in the first state | Only in the first state | Required; changes only by action |
| **Transaction** | Never | Never | Created only by code, never by a user |
| **Master** | While active | Only if unused | `archive` and `restore` provided automatically |
| **Reference** | By an administrator | No; archive | Same as Master |
| No profile | As today | As today | None |

Leave Configuration, Operational and Internal as labels, and let the compiler say "this profile has no behaviour yet".

Some documents need a small change after posting, such as a memo. Allow it explicitly:

```go
EditableAfter: []string{"memo"},   // target
```

### 3.4 Correct values

| Type | A rule must receive |
|---|---|
| Currency | `decimal.Decimal`, exact |
| Date | A date without time or zone |
| Link | `uuid.UUID` |
| Empty | A clear "not set", never a zero |

**Remove silent zeros.** An accessor given the wrong type or an unknown field name must return an error:

```go
debit, err := line.Decimal("debit")   // target
```

The driver converts values when it reads them, so no module ever meets a database type.

### 3.5 Rules that need to look something up

A hook receives a context and the record. It has no supported way to read another record. So "you cannot use an archived account" can only be written in an action, and is then missed when a draft is saved. Give hooks a **read-only** view of other entities, limited to the same company.

### 3.6 The module

Today a module is a set of files found through blank imports. Make it one value:

*Target:*

```go
var Module = def.Module{
	Name:       "ledger",
	Version:    "0.1.0",
	Entities:   []def.EntityDefinition{&Account, &Entry, &Line},
	Reports:    []def.ReportDef{TrialBalance},
	Roles:      []def.RoleTemplate{Bookkeeper, Clerk},
	Migrations: migrations.FS,
}
```

One value to register means nothing can be half registered. It also gives controls and contributions a place to live later. A `module` package with a manifest already exists; extend that idea or remove it, but do not keep both.

## 4. Compiler

The compiler's promise: **if it builds, the parts fit together.**

### 4.1 Working now

Names, links, duplicates, money stored as float, naming patterns, roles on the right field types, and transitions that name real states. The last is new and good: a misspelled state fails with the valid options listed.

### 4.2 To fix

| Problem | Fix |
|---|---|
| Parent and child reported as a cycle | Only real foreign keys count |
| `awo schema compile` prints messages without the entity's name | Print it; the data is already there |
| The cycle message starts with an empty name | Name both entities and fields |

### 4.3 Checks to add

| Check | Severity |
|---|---|
| A state no action can reach | Error |
| A state no action can leave, unless marked final | Warning |
| An action with no permission | Error |
| A line entity that is not a proper child | Error |
| A layout naming an unknown field, or leaving out a required one | Error |
| A report naming an unknown entity, field or permission | Error |
| A permission granted to no role | Warning |
| A row policy, until policies are enforced | Error |
| An action name that clashes with a system route | Error |

The first would have caught my stuck account.

### 4.4 One description, many readers

```mermaid
flowchart LR
    D[Definitions] --> C[Compiled schema]
    C --> S[Tables]
    C --> R[Runtime rules]
    C --> A[Routes and OpenAPI]
    C --> U[Screens]
    C --> P[Permissions]
    C --> T[Contract test]
```

Today the router and the screen generator each work out the address of an action, and they disagree. Rule for the MVP: **anything two parts need, the compiler decides once.**

## 5. Schema and migrations

### 5.1 Working now

Definitions become tables with types, checks, foreign keys, forced row-level security, `row_version` and timestamps. Risky changes wait for review and destructive ones are refused. My ledger needed no manual SQL.

### 5.2 To fix

| # | Problem | Fix |
|---|---|---|
| 1 | New tables are written alphabetically. The ledger worked only by luck: *account*, *entry*, *line* is also the right order | Use dependency order |
| 2 | `awo schema check` fails on a clean database, on `platform_idempotency_key` | Treat it as infrastructure |
| 3 | The migrations package does not compile until the first file exists | Scaffold it with one, or embed so that empty is allowed |
| 4 | The generator needs a binary that already includes the new entity but not its missing migration | Follows from 3 and from `def.Module` |

### 5.3 Protection in the database

The runtime is the first guard. For documents, add a second one, generated from the profile:

- A **Transaction** table refuses `UPDATE` and `DELETE`.
- A **Document** table refuses changes to locked columns outside the first state.

Then a mistake in a handler, a script or a future route still cannot change a posted record.

Rules only the application knows, such as "debits equal credits", stay in the module. The module may add its own SQL migration for them, and a guide should show how.

## 6. Runtime

### 6.1 The executor

K1-3 gives one path for create, update, delete and actions:

```
who, which company → allowed? → BEGIN → repeat request? → lock record
→ version → state → protected fields → write, audit, event → COMMIT
```

This is the right design. **Finish it instead of adding to it.**

| Missing step | Why |
|---|---|
| Is this record editable in its present state? | Section 2.2, item 4 |
| Is the parent editable? | For lines |
| Does the row policy allow this row? | Section 6.3 |
| Lines | Validated and saved with the parent |
| Record the action's name in the audit | History should say "posted", not "status changed" |

### 6.2 Writes from inside an action

An action can write other records. Two rules are needed:

1. **Setting a state is explicit.** Replace the silent bypass with a named operation: `entries.CreateIn("posted", data)`, allowed only in the entity's own module.
2. **Those writes follow the same locks.** Changing a posted entry from an action is refused too.

### 6.3 Row policies

`PermissionSet.Policy` promises to limit rows, and nothing applies it. Apply it once, in the repository, to every read, count, update, delete and link lookup. Until then, refuse to start when a policy is declared. Silence is the dangerous part.

### 6.4 Concurrency

Thirty simultaneous requests under Go's race detector reported a data race in `contrib/pgx/link_references.go:54`, where a cache is filled during the first requests. `EntityHandler.exec()` in `api/handler/crud.go` builds its executor in the same unprotected way; I saw that by reading, not in the report.

Build both at start-up, and add parallel API requests to CI. Your new contention test uses several connections, which is the right direction, but it calls the executor directly and does not go through the API handler where the second one lives.

### 6.5 Repeated requests

They work. One flaw: the repeated answer shows `created_at` and `updated_at` as year 1. Return the stored answer unchanged.

### 6.6 Numbering

Works through Redis, and gaps are normal: my second run started at `JE-2026-00004`. That is fine for a basic application. State clearly that **official gap-free numbers are not in this MVP**. Your numbering specification already explains why they need PostgreSQL.

### 6.7 Errors

Good messages already: *"post" cannot be applied in state "posted"; it applies in draft*. Two changes:

- Use the label, not the technical name, for messages shown to people.
- When a module returns an ordinary error, the user gets "An unexpected error occurred" with no reference. Include the request ID so a developer can find it.

## 7. Reports

A business application without a report is only data entry. This is the largest piece that does not exist at all.

*Target:*

```go
var TrialBalance = def.ReportDef{
	Name:       "trial_balance",
	Label:      "Trial Balance",
	Permission: "ledger.report.read",
	Params: []def.ParamDef{
		{Name: "as_at", Type: def.FieldTypeDate, Required: true},
	},
	SQL: `
		SELECT a.code, a.name, SUM(l.debit) AS debit, SUM(l.credit) AS credit
		FROM ledger_journal_line l
		JOIN ledger_journal_entry e ON e.id = l.journal_entry_id
		JOIN ledger_account a ON a.id = l.account_id
		WHERE e.status <> 'draft' AND e.entry_date <= @as_at
		GROUP BY a.code, a.name ORDER BY a.code`,
	Columns: []def.ReportColumn{
		{Name: "code"}, {Name: "name"},
		{Name: "debit", Type: def.FieldTypeCurrency, Total: true},
		{Name: "credit", Type: def.FieldTypeCurrency, Total: true},
	},
}
```

| Decision | Choice | Reason |
|---|---|---|
| Query language | Plain SQL written by the developer | Every business developer knows it; a query builder never covers enough |
| Safety | Named parameters, a read-only transaction, row-level security, a time limit | A report cannot write or see another company |
| Output | JSON for the screen, CSV for download | Enough to begin |
| Screen | Filters, table, totals; generated | No front-end code |

**Remember:** row-level security separates companies, but not users within a company. A report's own permission decides who may run it.

The existing `report` package builds SQL from a structure and joins only through declared relations, which do not compile for lines today. Keep it out of the MVP and return to it when a report builder is needed.

## 8. Platform entities

A framework needs only what **every** application needs on its first day.

### 8.1 Needed

| Entity | Now | Finish |
|---|---|---|
| Tenant | Table; every service method returns "not implemented" | Create, suspend; sign-in name; time zone and currency |
| User | Table and sign-in | Create, set and change password, disable |
| Role | Table with four roles | Per company; edit by administrator |
| Role permission | Table, **empty** on a new database | Filled from `def.Module` |
| User role | Table | Grant and remove, by screen and command |
| Session | **Works** | List and revoke |
| Audit log | Written | Read it back |
| Setting | Service exists | Typed settings declared by a module |
| Idempotency key, outbox | **Works** | Clean-up; see and retry failures |

### 8.2 Not needed

Organisations, feature flags, per-company modules, custom fields, notifications, mail, attachments.

**Remove them from the default application**, rather than leaving them half working. Keep the code, but let an application add them by name:

*Target:*

```go
app.Main(app.App{
	Name:    "books",
	Modules: []def.Module{platform.Core, ledger.Module},
})
```

`platform.Core` holds only the first table. A new developer then sees a small, working system instead of sixteen menu entries.

### 8.3 First run

```bash
books db migrate
books tenant create demo --admin-email me@example.com
#  → Company "demo" created. Set a password: http://localhost:8080/setup/…
books serve
```

Today this takes about ten SQL statements. I typed them for every test.

## 9. API

### 9.1 Routes

| Route | State |
|---|---|
| List, create, read, update, delete | **Works** |
| Create and update **with lines** | **Missing** |
| `POST /{module}/{resource}/{id}/{action}` | **Works** |
| `GET .../{id}/history` | **Broken**: always empty at my last test; no server passes it the audit reader |
| `GET /reports/{module}/{name}` | **Missing** |
| Set and change password | **Missing** |

### 9.2 Creating an entry

*Target:* one request.

```http
POST /api/v1/ledger/journal_entries

{
  "entry_date": "2026-12-29",
  "memo": "Cash sale",
  "lines": [
    { "account_id": "…", "debit": "1000.00" },
    { "account_id": "…", "credit": "1000.00" }
  ]
}
```

### 9.3 Rules to settle before others depend on them

| Rule | Today | MVP |
|---|---|---|
| Unknown field on create | Ignored, answers `201` | `422`, naming it |
| Money | JSON number | Text, so no precision is lost |
| Date | `2026-12-29T00:00:00Z` | `2026-12-29`; a time and zone can shift the day |
| Unchanged protected field on update | Refused | Accepted if equal |
| Action address | Router and screens disagree | One, from the compiler |

These are cheap now and expensive after the first application is written against them.

## 10. UI layouts

The files for screens have not changed since I tested them in a browser at the previous commit, so those results still stand.

### 10.1 Repairs

| # | A person tries to… | What happens | Fix |
|---|---|---|---|
| 1 | Save a form with a minimum or maximum | The button greys out forever | Use amis's rule names, `minimum` and `maximum`. I confirmed this fix |
| 2 | Save an edit | `400`: the method is sent as lowercase `patch` | Upper-case it in the browser shell |
| 3 | Save an edit, after fix 2 | `422`: protected fields are sent back | Send only changed, writable fields |
| 4 | Press an action | `404`: wrong address. After that it would still lack `row_version` | Address from the compiler; include the version |
| 5 | Delete from the record page | `422`: no `row_version` | Include it |
| 6 | Use a layout with sections or tabs | An empty form | Read the section's own field list |
| 7 | Open a record | An empty panel above the data | Remove it |
| 8 | Use a menu as a clerk | Sees everything | Filter by the user's permissions |

**A ninth, from your newest commit:** the server now requires a version for each record in a bulk delete, which is right. The list screen still sends plain `ids`, so *Delete selected* will answer `422` for every entity until it sends `records` with `id` and `row_version`.

### 10.2 Five layouts

| Layout | For | Contains |
|---|---|---|
| **List** | Everything | Search, filters, sort, pages, *New* |
| **Form** | Master, Reference | Sections, one or two columns |
| **Document** | Documents | Header, lines, totals, state, allowed actions, history |
| **Report** | Reports | Parameters, table, totals, CSV |
| **Sign-in and setup** | People | Company name, not a UUID |

The Document layout for a ledger entry:

```
Journal Entry  JE-2026-00004          ● Draft        [ Save ] [ Post ]
Date [ 29 Dec 2026 ]     Memo [ Cash sale                          ]

 #   Account                     Debit         Credit
 1   1000 · Cash              1,000.00
 2   4000 · Sales                            1,000.00
 +   Add line
                              1,000.00       1,000.00

[ Lines ]  [ History ]
```

After posting, the same screen shows plain text instead of inputs, and *Reverse* instead of *Save* and *Post*.

### 10.3 Rules

1. **No layout is needed.** The profile gives a good default.
2. A layout arranges fields. It never repeats their rules.
3. The state and the user's permissions decide which buttons appear. The server still decides what is allowed.
4. An error appears beside its field, including the line number.
5. Developers can replace one page without losing the rest. `PageBuilders` already allows this.

### 10.4 Works without internet

The page loads amis and its icons from public CDNs. Serve the copy already in `web/sdk`. Versions differ (6.7.0 requested, 6.13.0 stored), so test after the change.

**Stay on amis for this MVP.** The generator produces a neutral tree first, so a different renderer can be added later without touching any application.

## 11. Application shell and CLI

This section turns Awo from a repository into a framework.

### 11.1 The shell

*Target:* the whole `main.go` of an application.

```go
package main

import (
	"awo.so/awo/app"
	"awo.so/awo/def"
	"awo.so/awo/platform"

	"example.com/books/ledger"
)

func main() {
	app.Main(app.App{
		Name:    "books",
		Modules: []def.Module{platform.Core, ledger.Module},
	})
}
```

The result is one binary, `books`, that can serve, migrate and administer itself.

**How to get there:** move the code now in `cmd/awo` into a public package `app`. Then `cmd/awo`, `cmd/server` and `cmd/migrate`, over 1,100 lines in their main files alone, become one small caller each, or disappear. The blank imports go too.

### 11.2 Commands

| Command | State |
|---|---|
| `awo new app`, `new module`, `new entity`, `new report` | Module is **broken**; others missing or partial |
| `serve` | **Works** |
| `db migrate`, `db status` | **Works** as `migrate up`, `migrate status` |
| `db generate` | **Works**, except the order |
| `schema validate`, `inspect` | **Works** |
| `schema check` | **Broken** on a clean database |
| `tenant create`, `list` | **Missing** |
| `user create`, `reset-password`, `grant` | **Missing** |
| `doctor` | **Works** |

Two programs, one codebase: **`awo`** creates projects, and **`books`** runs one. Finding the project and building automatically, as in your CLI design, can wait.

### 11.3 Rules

Non-zero exit on failure. `--json` for data. A flag for every question. A clear error when a company is not named. Never print a password; print a one-time link.

## 12. Code generation

### 12.1 What is generated

| Output | When | Owner |
|---|---|---|
| Project, module, entity, report | Once | Developer |
| Migration | Per change | Developer, after review |
| Tables' rules, routes, screens, OpenAPI | Always, from the definition | Framework |

### 12.2 The first ten minutes

*Target:*

```bash
awo new app books && cd books
awo new entity ledger account --profile master \
    --field "code:data,required,unique" --field "name:data,required"
awo new entity ledger journal_entry --profile document \
    --field "entry_date:date,required" --field "memo:data" \
    --lines "journal_line: account_id:link(ledger_account),required debit:currency credit:currency"
go run . db generate --name ledger
go run . db migrate
go run . tenant create demo --admin-email me@example.com
go run . serve
```

After this, a person can open a browser and save a draft entry. The developer then writes only the balancing rule and the trial balance. **Those two pieces are the business.** Everything else should be Awo.

### 12.3 The rule for templates

`awo new module` has produced code that does not compile in both commits where I tested it. CI must run every template, compile the result, migrate it, and run its tests. Otherwise it will break again.

### 12.4 Typed access

`line.Data["debit"]` compiles even when misspelled. Generate a small typed view:

```go
line := journalline.From(rec)
total = total.Add(line.Debit())   // target
```

For this MVP, section 3.4 is the minimum: exact values and errors instead of zeros. Generate typed views next if time allows. They are Awo's best argument against Python frameworks.

## 13. Testing and the public surface

### 13.1 Tests

All 76 test packages pass at this commit on a migrated database. **None of them caught money reading as zero, or a posted entry being edited.** The tests check the parts of the framework; none behaves like an application using it.

| Add | Finds |
|---|---|
| **The ledger as an outside application, in CI** | Everything in section 2 |
| Contract test: each generated screen matches a real route and can save | Repairs 3 to 6 |
| One browser test: draft, edit, post, reverse | Most of the repairs in 10.1 |
| Parallel requests with `-race` | Section 6.4 |
| CI migrates before testing | At the previous commit, five packages failed on an empty database |

### 13.2 Tests for application developers

*Target:*

```go
func TestUnbalancedEntryIsRefused(t *testing.T) {
	a := awotest.Start(t, ledger.Module)
	clerk := a.User("clerk")
	e := clerk.Create("ledger.journal_entry", unbalanced)
	clerk.Do("post", e).ExpectError("ledger.unbalanced")
}
```

It uses a real PostgreSQL and the real rules. This could be the feature that makes developers choose Awo, and Awo's own tests would use it too.

### 13.3 What is public

Nearly every package can be imported by anyone today. Once people do, it cannot change. Before the first release, choose:

| Public | Internal |
|---|---|
| `def`, `app`, `awotest`, `filter`, `platform`, error types | Compiler, registry, router, handlers, SDUI, drivers, generators |

There are also two ways to define an entity, `def` and `sdk`. **Keep `def` and remove `sdk`.** Two ways means two sets of documentation, and the scaffold and examples already disagree.

### 13.4 Documentation

Four pages are enough: *Start in ten minutes*, *Build a ledger*, *Reference* (generated from the code) and *Deploy*. A CI job should run the code in the second.

## 14. Delivery plan

```mermaid
flowchart LR
    F0[F0 Correct] --> F1[F1 Documents]
    F0 --> F2[F2 Screens]
    F1 --> F3[F3 Shell]
    F2 --> F3
    F1 --> F4[F4 Reports]
    F3 --> F5[F5 Release]
    F4 --> F5
```

| Stage | Contents | Size | Exam checks passed |
|---|---|---|---|
| **F0 Correct** | Money and typed values, record locking by state, row policies, race fixes, unknown fields refused, CI on a migrated database | M | 5, 9, 11, 16 |
| **F1 Documents** | Parent and child compile; lines in definition, schema, runtime and API; explicit state on create; reads in hooks | L | 2, 6, 7, 10 |
| **F2 Screens** | The nine repairs, the Document layout with lines, history, permission filtering, contract and browser tests | L | 15, 18, 19 |
| **F3 Shell** | `def.Module`, `app.Main`, `platform.Core`, tenant and user commands, templates that compile | M | 1, 4, 14 |
| **F4 Reports** | Definition, runner, route, screen, CSV | M | 20 |
| **F5 Release** | Ledger outside the repository, second application, four documents, licence, `v0.1.0` | M | All 20 |

Sizes compare stages with each other; they are not durations. Checks 3, 8, 12, 13 and 17 already pass and must stay passing.

### 14.1 How this fits your K plan

| Yours | Here |
|---|---|
| K0, K1-1, K1-2, K1-3 | Done |
| K1: minimal capabilities, controls, contributions | First work after this MVP |
| K1: approval | After that |
| K2: event delivery | Later |
| K3: history | F2 |
| K3: matrix, explain, attachments | Later |

**The change I recommend:** pause new kernel ideas after K1-3, and make what exists correct and usable. The executor is good, but an application cannot rely on it while money reads as zero and posted records can be edited.

### 14.2 First ten commits

| # | Commit | Failing test to write first |
|---|---|---|
| 1 | The driver returns `decimal.Decimal`; accessors return errors | A stored 1000.00 reads as 1000 in a hook and an action |
| 2 | Documents lock outside their first state, for update and delete | Edit a submitted expense |
| 3 | Row policies applied in the repository | A clerk lists another user's sessions |
| 4 | Caches built at start-up | Parallel requests with `-race` |
| 5 | Unknown fields refused on create | `colur` gives `422` |
| 6 | CI migrates first; `schema check` ignores infrastructure | CI on an empty database |
| 7 | One-to-many relations are not cycles | Entry and line compile |
| 8 | Migrations in dependency order | A child whose name sorts before its parent |
| 9 | Action address from the compiler | Router and screens agree |
| 10 | Copy Appendix A into `examples/ledger` with tests for checks 7 to 13 | The ledger itself |

**Commit 10 matters most.** From then on, progress is the number of exam checks that pass.

## 15. What you can claim at the end

**With confidence:**

> Awo builds basic business applications in Go: master records, documents with lines, states and rules, permissions, history and reports. One definition gives you the database, API and screens. Each company's data is separated by the database itself.

| You can build | Not yet |
|---|---|
| Ledger, petty cash, expense claims | Multi-level approvals |
| Simple invoicing and receipts | Official gap-free tax numbers |
| Purchase requests, stock in and out | Stock valuation shared across modules |
| Loan and equipment registers | Offline or device-connected screens |
| Service jobs, membership lists | Long-running workflows |

**Do not claim yet:** production-ready for regulated accounting, a stable API, or large scale. Call it `v0.1.0` and say the API may change.

**Then the business applications.** The first should be the real ledger, because every other module posts to it. That is also when controls and contributions are needed, and there will be two real modules to design them with.

## 16. Decisions

| # | Decision | My recommendation |
|---|---|---|
| 1 | Pause controls, contributions and approval until after this MVP? | Yes |
| 2 | Reports as plain SQL? | Yes |
| 3 | Remove `sdk` and keep `def`? | Yes |
| 4 | Take unfinished platform modules out of the default app? | Yes |
| 5 | Stay on amis? | Yes |
| 6 | Licence? | Yours to choose, and needed before `v0.1.0`. The repository has none |
| 7 | Does `go get awo.so/awo` work for others? | Test it. I could not load `awo.so/awo` from here, and an outside application depends on it |

---

## Appendix A: the ledger that runs today

This compiled and ran at `f9ef7d5`. It includes the workarounds, marked with comments.

```go
package ledger

import "awo.so/awo/def"

func num(v float64) *float64 { return &v }

func crud(entity string) def.PermissionSet {
	p := "ledger." + entity + "."
	return def.PermissionSet{
		Create: []string{p + "create"}, Read: []string{p + "read"},
		Write: []string{p + "update"}, Delete: []string{p + "delete"},
	}
}

var Account = def.SystemDefinition{
	Name: "account", Module: "ledger", Label: "Account", Profile: def.ProfileMaster,
	Fields: []def.FieldDef{
		{Name: "code", Type: def.FieldTypeData, MaxLen: 20, Required: true, Searchable: true},
		{Name: "name", Type: def.FieldTypeData, MaxLen: 100, Required: true, Searchable: true},
		{Name: "kind", Type: def.FieldTypeSelect, Required: true, MaxLen: 20,
			Options: []string{"asset", "liability", "equity", "income", "expense"}},
		{Name: "status", Type: def.FieldTypeSelect, Role: def.RoleState, MaxLen: 20,
			Options: []string{"active", "archived"},
			Default: func() any { return "active" }, DefaultSQL: "'active'", Required: true},
	},
	Indexes:     []def.IndexDef{{Name: "uq_ledger_account_code", Columns: []string{"tenant_id", "code"}, Unique: true}},
	Permissions: crud("account"),
}

var Entry = def.SystemDefinition{
	Name: "journal_entry", Module: "ledger", Label: "Journal Entry", LabelPlural: "Journal Entries",
	Profile: def.ProfileDocument,
	Fields: []def.FieldDef{
		{Name: "number", Type: def.FieldTypeNamingSeries, Role: def.RoleNumber, Series: "JE-{YYYY}-{SEQ:5}", MaxLen: 30},
		{Name: "entry_date", Type: def.FieldTypeDate, Required: true},
		{Name: "memo", Type: def.FieldTypeData, MaxLen: 200},
		{Name: "status", Type: def.FieldTypeSelect, Role: def.RoleState, MaxLen: 20,
			Options: []string{"draft", "posted", "reversed"},
			Default: func() any { return "draft" }, DefaultSQL: "'draft'", Required: true},
		{Name: "reversal_of", Type: def.FieldTypeLink, LinkTarget: "ledger_journal_entry"},
	},
	// Workaround: declaring the lines here fails to compile as a circular dependency.
	Actions: []def.ActionDef{
		{Name: "post", Label: "Post", Kind: def.ActionKindTransition, From: []string{"draft"}, To: "posted",
			Permission: "ledger.journal_entry.post", HandlerFunc: checkBalanced},
		{Name: "reverse", Label: "Reverse", Kind: def.ActionKindTransition, From: []string{"posted"}, To: "reversed",
			Permission: "ledger.journal_entry.reverse", HandlerFunc: reverse},
	},
	Permissions: func() def.PermissionSet {
		p := crud("journal_entry")
		p.Actions = map[string][]string{"post": {"ledger.journal_entry.post"}, "reverse": {"ledger.journal_entry.reverse"}}
		return p
	}(),
}

var Line = def.SystemDefinition{
	Name: "journal_line", Module: "ledger", Label: "Journal Line",
	Fields: []def.FieldDef{
		{Name: "journal_entry_id", Type: def.FieldTypeLink, LinkTarget: "ledger_journal_entry", Required: true, Immutable: true},
		{Name: "account_id", Type: def.FieldTypeLink, LinkTarget: "ledger_account", Required: true},
		{Name: "debit", Type: def.FieldTypeCurrency, Min: num(0), Default: func() any { return "0" }, DefaultSQL: "0"},
		{Name: "credit", Type: def.FieldTypeCurrency, Min: num(0), Default: func() any { return "0" }, DefaultSQL: "0"},
	},
	Permissions: crud("journal_line"),
}

func init() {
	def.Register(&Account)
	def.Register(&Entry)
	def.Register(&Line)
}
```

```go
package ledger

import (
	sqldriver "database/sql/driver"
	"fmt"

	"github.com/shopspring/decimal"

	"awo.so/awo/def"
	"awo.so/awo/filter"
	"awo.so/awo/runtime"
)

// Workaround: GetDecimal returns 0 for values read from the database.
func money(v any) (decimal.Decimal, error) {
	if x, ok := v.(sqldriver.Valuer); ok {
		var err error
		if v, err = x.Value(); err != nil {
			return decimal.Decimal{}, err
		}
	}
	return decimal.NewFromString(fmt.Sprint(v))
}

func refuse(code, msg string) error {
	return &runtime.BusinessError{Code: "ledger." + code, Message: msg, Status: 409}
}

func checkBalanced(ac *def.ActionContext) (*def.ActionResult, error) {
	lines, err := ac.Runtime.Repo("ledger_journal_line").Query(ac.Ctx,
		filter.Eq("journal_entry_id", ac.RecordID), def.WithActionLimit(1000))
	if err != nil {
		return nil, err
	}
	if len(lines) < 2 {
		return nil, refuse("too_few_lines", "a journal entry needs at least two lines")
	}
	var dr, cr decimal.Decimal
	for _, l := range lines {
		d, err := money(l.Data["debit"])
		if err != nil {
			return nil, err
		}
		c, err := money(l.Data["credit"])
		if err != nil {
			return nil, err
		}
		dr, cr = dr.Add(d), cr.Add(c)
	}
	if !dr.Equal(cr) || dr.IsZero() {
		return nil, refuse("unbalanced", fmt.Sprintf("debits %s and credits %s must be equal", dr, cr))
	}
	return nil, nil
}

func reverse(ac *def.ActionContext) (*def.ActionResult, error) {
	entries, lineRepo := ac.Runtime.Repo("ledger_journal_entry"), ac.Runtime.Repo("ledger_journal_line")
	orig, err := entries.Get(ac.Ctx, ac.RecordID)
	if err != nil {
		return nil, err
	}
	// Relies on a handler being able to create a record already in "posted".
	rev, err := entries.Create(ac.Ctx, map[string]any{
		"entry_date": orig.Data["entry_date"], "memo": "Reversal", "reversal_of": ac.RecordID, "status": "posted",
	})
	if err != nil {
		return nil, fmt.Errorf("create reversal: %w", err)
	}
	lines, err := lineRepo.Query(ac.Ctx, filter.Eq("journal_entry_id", ac.RecordID), def.WithActionLimit(1000))
	if err != nil {
		return nil, err
	}
	for _, l := range lines {
		if _, err := lineRepo.Create(ac.Ctx, map[string]any{
			"journal_entry_id": rev.ID, "account_id": l.Data["account_id"],
			"debit": l.Data["credit"], "credit": l.Data["debit"],
		}); err != nil {
			return nil, fmt.Errorf("create reversal line: %w", err)
		}
	}
	return nil, nil
}
```

**Not safe for real use:** posted entries can still be edited and deleted (section 2.2). It also does not stop one line having both a debit and a credit; a declared `Check` can do that today.

## Appendix B: the ledger we want

*Target.* The same application when the MVP is finished.

```go
var Account = def.Master("ledger", "account",
	def.Data("code").Required().Unique(),
	def.Data("name").Required(),
	def.Select("kind", "asset", "liability", "equity", "income", "expense").Required(),
)

var Entry = def.Document("ledger", "journal_entry",
	def.Number("number", "JE-{YYYY}-{SEQ:5}"),
	def.Date("entry_date").Required(),
	def.Data("memo"),
).
	WithLines("lines", Line, def.MinRows(2)).
	States("draft", "posted", "reversed").
	Action("post", def.From("draft"), def.To("posted"), checkBalanced).
	Action("reverse", def.From("posted"), def.To("reversed"), reverse)

func checkBalanced(ac *def.ActionContext) error {
	debit, credit := ac.Lines("lines").Sum("debit"), ac.Lines("lines").Sum("credit")
	if !debit.Equal(credit) {
		return ac.Refuse("unbalanced", "Debits %s and credits %s must be equal", debit, credit)
	}
	return nil
}
```

The short constructors are a later convenience over the same `def` structures, not a second system. What matters is what has **disappeared**: status fields, permission lists, type conversions, line queries and registration. Compare it with Appendix A to see the distance left to travel.

## Appendix C: defects to fix

| # | Defect | How I know | Stage |
|---|---|---|---|
| C1 | `GetDecimal` returns 0 for stored amounts | Ran it at `f9ef7d5` | F0 |
| C2 | A Document can be edited and deleted after its first state | Ran it at `f9ef7d5` | F0 |
| C3 | Row policies are never applied | Ran it at `98d80f9`; no code applies them at `f9ef7d5` | F0 |
| C4 | Data race in `link_references.go:54` | Race detector at `f9ef7d5` | F0 |
| C5 | `EntityHandler.exec()` caches without protection | Read | F0 |
| C6 | Unknown and custom fields dropped on create with `201` | Ran it at `98d80f9` | F0 |
| C7 | CI tests an empty database | Ran it at `98d80f9`; CI file unchanged | F0 |
| C8 | `schema check` fails on a clean database | Ran it at `f9ef7d5` | F0 |
| C9 | Parent and child do not compile | Ran it at `f9ef7d5` | F1 |
| C10 | Generated migrations are alphabetical | Ran it at `98d80f9`; same order at `f9ef7d5` | F1 |
| C11 | A handler can create a record in any state | Ran it at `f9ef7d5` | F1 |
| C12 | A Master compiles with no action to archive it | Ran it at `f9ef7d5` | F1 |
| C13 | Nine screen faults (10.1) | Eight in the browser at `98d80f9`, UI files unchanged; the ninth by reading `4ad6e4d` | F2 |
| C14 | History always empty | Ran it at `98d80f9`; still not connected | F2 |
| C15 | Repeated answer shows timestamps as year 1 | Ran it at `f9ef7d5` | F2 |
| C16 | `awo new module` does not compile | Compiled at `98d80f9`; template unchanged | F3 |
| C17 | No permissions, grants or user creation on a new database | Ran it at both | F3 |
| C18 | The server cannot be started from another repository | Read; definitions alone do compile outside | F3 |
| C19 | Diagnostics do not name the entity | Ran it at `98d80f9` | F3 |

**Not checked:** PostgreSQL 15, Temporal, performance under load, and browsers other than Chrome.
