# Setu — Product Brief

**Version:** 0.1 (discovery draft)
**Status:** Working hypothesis document. **No customer validation has been completed yet.**

This brief records the founding product direction and the assumptions that discovery must test. Each statement is labelled so that decisions, hypotheses and open questions are not confused.

### How to read this document

- **Founding decision** — a deliberate product choice made at inception; it guides discovery but may be revisited if evidence strongly contradicts it.
- **Hypothesis** — a belief about customers, workflows or value that must be validated with real manufacturers before significant engineering investment.
- **Open question** — unresolved; needs evidence from discovery or a technical feasibility spike.
- **Evidence** — findings confirmed by customer research or technical testing. **None recorded yet.**

---

## 1. Problem statement

### The problem (hypothesis to validate)

Small and medium-sized manufacturers run their operations across several disconnected software applications. Accounting and statutory records typically live in TallyPrime; order registers, production schedules, dispatch trackers and purchase trackers live in Microsoft Excel workbooks; sales and stock may live in a cloud application such as Zoho Inventory. Customer enquiries and purchase orders arrive through email, phone and messaging.

Because these applications do not exchange data, staff repeatedly copy the same information from one system to another:

- A confirmed sales order is entered in email or a spreadsheet, then re-typed into TallyPrime for accounting and into a stock system for fulfilment.
- Purchase orders raised with suppliers are maintained separately from accounting entries and incoming stock records.
- Stock quantities in the inventory system, spreadsheet trackers and TallyPrime drift apart, forcing reconciliation.
- Production completion is recorded on a shop-floor tracker or spreadsheet and later re-entered to update inventory and invoicing.
- Customer and supplier details are created and updated independently in each application.

### Consequences (hypotheses)

- **Wasted labour:** administrative staff spend hours each week re-keying data.
- **Errors:** transcription mistakes cause wrong quantities, prices, GST details or outstanding balances.
- **Delays:** invoicing, dispatch and purchasing wait on manual updates.
- **Poor visibility:** no reliable, current view of orders or stock across systems.
- **Key-person risk:** knowledge of the transfer process lives with a few individuals.
- **Costly alternatives:** custom integrations are expensive to build and maintain; full ERP replacement is disruptive, lengthy and often oversized for the business.

### Why now / why unsolved (hypotheses)

- Indian SMB manufacturers often lack in-house IT teams to build and maintain integrations.
- Existing integration platforms are largely oriented to SaaS-to-SaaS workflows and do not account well for on-premise accounting software such as TallyPrime.
- Global iPaaS pricing and complexity can be a poor fit for smaller Indian manufacturers.

**What discovery must establish:** which of these pains are most severe, how often they occur, what they cost per month in staff time and errors, what workarounds businesses use today, and whether they will pay to solve them.

---

## 2. Target market

**India-first.** Setu is designed for Indian small and medium-sized manufacturers. The first market is India; expansion beyond it is not planned for the initial phases.

### Candidate customer segments (research candidates — not validated commitments)

| Segment | Initial rationale (hypothesis) | What to test |
| --- | --- | --- |
| Metal fabrication and engineering | Order-driven job work with bills of materials, production tracking and frequent dispatch updates. | Whether order and production data mostly live in Excel and TallyPrime; volume of documents. |
| Electrical components and equipment | Large SKU counts and stock movement between assembly, sales and accounting. | Whether stock reconciliation between Zoho Inventory/Excel and TallyPrime is a top pain. |
| Plastic products | Batch manufacturing with raw-material and finished-goods stock movements. | Whether batch-level tracking creates repeated re-entry. |
| Packaging manufacturers | Recurring orders from repeat customers, often managed in spreadsheets. | Order-to-invoice cycle time and re-entry frequency. |
| Job-work and batch manufacturing businesses | High document volume per order; progress updates needed by customers. | Whether production completion updates are a frequent, painful sync problem. |

These segments are **starting hypotheses** for discovery. We have not established which segment has the most acute problem, highest willingness to pay or fastest sales cycle.

### Market assumptions to test

- Target businesses have outgrown manual spreadsheets but are not ready for a full ERP rollout.
- TallyPrime is widely used for accounting and statutory compliance in this market (to be confirmed segment by segment).
- Cloud-hosted Excel workbooks (OneDrive/SharePoint) or Zoho Inventory are common enough among target businesses to justify building those connectors first.
- Businesses will adopt a third-party integration layer and grant it access to their accounting, inventory and spreadsheet data.
- A self-serve or low-touch sales model can work at an SMB-friendly price point; this is unproven.

---

## 3. Ideal customer profile (proposed — requires validation)

The following ICP is a **proposal**, not a validated profile. Company-size bands, turnover ranges and thresholds are placeholders chosen to make discovery conversations concrete.

| Attribute | Proposed ICP (hypothesis) | Validation needed |
| --- | --- | --- |
| Geography | India | Regional differences (e.g. manufacturing clusters) may matter. |
| Industry | Small or medium manufacturer in one of the candidate segments above. | Which segment(s) to target first. |
| Size | Roughly 20–200 employees or ₹10–100 crore annual turnover. | Actual size band where pain and ability to pay intersect. |
| Accounting | Uses TallyPrime (desktop/on-premise edition). | Edition, version and willingness to install a local agent. |
| Operational tools | Uses cloud-hosted Excel workbooks for order, production or dispatch tracking; may use Zoho Inventory. | Actual application mix and workbook structures. |
| Operational profile | Recurring order-to-dispatch cycles with meaningful document volume (for example, dozens to hundreds of orders per month). | Minimum volume at which automation value exceeds setup effort. |
| Buyer | Owner, managing director, operations head or finance head. | Who feels the pain, who approves spend, who implements. |
| Day-to-day user | Accounts executive, purchase/sales coordinator, production planner or store keeper. | Digital comfort and training needs. |
| Buying trigger | Growth in order volume, repeated errors, month-end reconciliation pain, customer pressure on delivery visibility, or key staff turnover. | Which triggers actually create urgency. |

### Likely poor-fit customers (initial view)

- Large enterprises requiring ERP-grade governance, custom SLAs and deep process coverage.
- Businesses looking to replace their accounting or ERP system rather than connect existing applications.
- Businesses with no recurring cross-application data movement.
- Businesses unwilling to authorise third-party access to business data or install a local agent.
- Sole proprietors with very low document volumes, where manual entry is cheaper than any subscription.

---

## 4. Product positioning

### Positioning statement

For Indian small and medium-sized manufacturers whose business applications do not talk to each other, **Setu** is an integration and workflow automation platform that connects the software they already use and automates routine data movement between it. Unlike ERP suites, Setu does not replace existing systems; unlike custom integration projects, Setu is configured rather than coded.

### Integration-first approach (founding decision)

- Setu integrates existing business software rather than replacing ERP, accounting, inventory or CRM systems.
- Existing applications remain the systems of record for their domains; Setu moves and synchronises data between them.
- Connectors for widely used applications (starting with Excel, TallyPrime and Zoho Inventory as candidates) reduce the need for custom development.
- The long-term goal is to be the reliable integration layer connecting manufacturing business operations.

### Differentiation hypotheses

- **India-first:** designed around the realities of Indian SMB manufacturing, including on-premise TallyPrime, without exposing local systems to the public internet.
- **Time to value:** connect and automate a first workflow in hours or days, not weeks.
- **Reliability and visibility:** users can see what ran, what failed and why, and recover safely.
- **Accessible pricing and complexity:** built for businesses without IT teams.

These differentiators are **assumptions** until tested against alternatives (manual workarounds, Tally consultants, global iPaaS vendors, custom developers).

---

## 5. Customer workflow hypotheses

Each workflow below is a hypothesis. Directionality, source of truth and priority are unknown and must be tested in discovery. All are **not implemented**.

| # | Workflow | Hypothesis description | Value hypothesis | Key questions |
| --- | --- | --- | --- | --- |
| 1 | **Sales order synchronisation** | A confirmed sales order captured in Excel or Zoho Inventory is created or updated in TallyPrime, and status changes flow back. | Removes duplicate order entry; speeds up invoicing and dispatch. | Where is the sales order first recorded? Which app is the source of truth? What happens on amendment or cancellation? |
| 2 | **Purchase order synchronisation** | A purchase order raised in one system (e.g. TallyPrime or Excel) is reflected in Zoho Inventory or the purchase tracker for follow-up and receipt. | Reduces procurement follow-up errors and duplicate entry. | Who raises POs and where? Are POs created for approval before being sent? |
| 3 | **Inventory synchronisation** | Stock quantities or movements recorded in Zoho Inventory, Excel or production are synchronised with TallyPrime stock records. | Reduces stock mismatches and reconciliation effort. | Is synchronisation one-way or two-way? How often? Are batch/lot details and valuations needed? |
| 4 | **Production completion updates** | When production of a job or batch completes, a production tracker (Excel) updates stock and/or accounting records and notifies sales/dispatch. | Faster dispatch readiness and invoicing; current WIP visibility. | How is completion recorded today? Which fields define a completed batch? |
| 5 | **Customer and supplier master data synchronisation** | New or updated customer/supplier records in one application are created or updated in the others. | Prevents duplicate or inconsistent master records. | Which system is authoritative? Who approves new masters? How are GSTIN and addresses handled? |

**Cross-workflow questions:** Are workflows simple one-way syncs or do they require validation, approvals, lookups, or multi-step logic? What exceptions occur most often, and who resolves them today?

---

## 6. Initial integration candidates

Final connector selection is subject to customer discovery and technical feasibility. No connector is implemented.

| Candidate | Role in the business | Why it is a candidate | Proposed integration approach (high level) | Feasibility questions |
| --- | --- | --- | --- | --- |
| **Microsoft Excel** (cloud-hosted workbooks) | Plans, order registers, purchase trackers, production and dispatch sheets. | Many target businesses already run operations in Excel; connecting it requires no new business software. | Microsoft Graph API against workbooks stored in OneDrive/SharePoint; Microsoft identity OAuth; read/append/update table rows. | How stable are workbook structures? Can users be guided to use Excel Tables? How are conflicts and concurrent edits handled? Licences and permissions required? |
| **TallyPrime** | Accounting, GST, stock records, sales and purchase documents. | Deeply embedded in Indian SMB accounting; most operational data lands here eventually. | Local connector agent on the customer's Windows machine reaching TallyPrime locally, communicating outbound to Setu cloud. | Supported TallyPrime releases and editions; XML/HTTP gateway, ODBC or TDL options; licensing; performance with large companies; reliability when Tally is closed; customer willingness to install an agent. |
| **Zoho Inventory** | Cloud inventory, sales orders, purchase orders, stock tracking. | Provides a modern API-first cloud system for businesses that have moved beyond spreadsheets. | Zoho REST APIs with OAuth 2.0; webhooks for events where available; polling as fallback. | Which subscription plans expose required APIs/webhooks? API rate limits? Data centre/region implications for Indian customers? Field coverage for manufacturing use cases? |

**Open scope questions:** Which two applications form the first end-to-end workflow? Does the MVP require TallyPrime (and therefore the local agent) or can it launch with cloud-only connectors? Is a templated workbook format acceptable, or must arbitrary existing workbooks be supported?

---

## 7. MVP scope (proposed)

The first usable release should let a real manufacturing business connect its applications and run at least one recurring workflow reliably, with visibility into what happened. Details below are **proposed** pending discovery.

### Core capabilities

1. **Organisation and user management**
   - Organisation sign-up, user invitations, minimal roles (owner/admin/member).
   - Strict isolation of every organisation's data, credentials and execution history.
2. **Application connections**
   - Connect at least two applications from the initial candidates.
   - Secure authorisation flows (OAuth for cloud apps; agent enrolment for TallyPrime if in scope).
   - Encrypted credential storage, connection testing and connection status.
3. **Workflow configuration**
   - Select a trigger (events from a connected app, schedule, or manual run).
   - Configure one or more actions against connected applications.
   - Map fields from trigger data to action inputs, with clear validation and error messaging.
   - A small set of proven workflow templates or guided setup paths for the first customer workflows.
4. **Workflow execution**
   - Durable background execution with unique execution IDs.
   - Idempotency so retries and duplicate deliveries do not create duplicate records.
   - Retries for transient failures; no blind retries for permanent failures.
   - Execution history per organisation, with per-step status and sanitised error messages.
   - Manual retry or replay of failed executions.
5. **Operational foundation**
   - Audit trail of key actions (connections, workflow changes, credential use).
   - Basic health monitoring and operational alerts for the Setu team.
   - Backup and restore procedures.

### Proposed MVP boundary

- Target **two to three connector candidates**, not a broad catalogue.
- Target a small number of validated workflows rather than an open-ended builder that supports arbitrary graphs.
- Prefer guided/template-based workflow setup for MVP; the full visual builder is planned for P5.
- TallyPrime inclusion in MVP depends on discovery priority and feasibility of the local agent; it is the key scope decision to resolve.

### MVP success criteria (proposed)

- At least a handful of design-partner businesses run a real workflow in production for multiple consecutive weeks.
- High execution success rate (target to be set) with failures visible and recoverable.
- Measurable time saved or errors avoided per customer.
- Willingness to pay a recurring subscription.

---

## 8. Non-goals

Setu is **not** initially intended to:

- **Replace ERP systems.** Setu connects existing ERP or business applications; it does not become an ERP suite.
- **Become an accounting application.** TallyPrime or another accounting system remains the books of record.
- **Become an inventory management system.** Setu synchronises stock data; it does not own warehouse or inventory operations.
- **Become a manufacturing execution system.** Setu does not schedule production, manage shop-floor machines or control quality processes.
- **Become a GST filing platform.** Setu does not file returns or act as a compliance portal; it may move data between systems that do.

Additional initial non-goals: custom bespoke integration projects for individual customers, on-premise hosting of the Setu cloud platform, and international markets.

---

## 9. Discovery questions

### Customer and problem questions

1. Which applications do you use daily for sales, purchase, stock, production and accounts? Who enters data into each?
2. What information do you re-enter in more than one place? How many hours per week, and by whom?
3. What was the last significant mistake caused by manual data entry, and what did it cost?
4. What workarounds exist today (Excel macros, a person who copies data, a consultant-built script)? What do they cost, and what is missing?
5. Who decides to buy software like this, who would set it up, and who would use it every day?
6. What would make you refuse to adopt a cloud integration tool? (Data access, trust, local agent installation, connectivity?)
7. Have you considered or attempted an ERP replacement? What happened?

### Workflow questions

1. Walk through a recent sales order from enquiry to invoice. Where is it recorded at each step?
2. Which application is the source of truth for customers, suppliers, items, stock and orders?
3. Which sync direction matters first (for example Excel → TallyPrime, or TallyPrime → Zoho Inventory)? Is two-way sync required?
4. Which exceptions occur most often (price changes, partial dispatch, order amendments, returns, cancelled orders)? How are they handled today?
5. How fresh must synchronised data be — seconds, minutes, hourly, or daily?
6. Would you trust automatic record creation, or do you need review/approval before data is written?

### Pricing and commercial questions

1. What do you currently spend on manual effort or consultants for this problem per month?
2. How do you prefer to pay — monthly or annual subscription, per organisation, per workflow, per document or transaction volume?
3. What price range feels clearly affordable, and what range feels too expensive to consider?
4. Would you pay for a short paid pilot? What outcome would justify continuing?
5. Who signs off on a purchase, and what procurement steps (vendor onboarding, GST invoice, security review) are required?

### Technical and feasibility questions

1. Which TallyPrime releases, editions and licences are in use? Is the company data on a single machine or multi-user? Which integration interfaces are available (XML/HTTP gateway, ODBC, TDL)? Are third-party local agents permitted by customers and their IT support?
2. How are Excel workbooks structured and stored (OneDrive, SharePoint, local)? Are Excel Tables used, who edits the files, and how often?
3. Which Zoho Inventory plans are in use, and are the required APIs and webhooks available? What are the rate limits?
4. Where are cloud data and backups stored, and are there data residency requirements?
5. What internet connectivity and uptime exist at the factory/office, and what should happen during outages?
6. What data volumes should be assumed (orders, stock items, line items per document, documents per day)?
7. What are the customer's expectations for audit logs, access control and user-level permissions?

---

## 10. Decision status summary

| Area | Status | Notes |
| --- | --- | --- |
| Product name, tagline, category | Founding decision | Setu; Connect. Automate. Grow.; iPaaS. |
| India-first focus on SMB manufacturers | Founding decision | Initial market; segments to be validated. |
| Integration-first positioning | Founding decision | Connect existing software, do not replace it. |
| Non-goals (ERP, accounting, inventory, MES, GST filing) | Founding decision | Guides scope; revisitable on strong evidence. |
| Initial connector candidates (Excel, TallyPrime, Zoho Inventory) | Founding candidate set | Final selection depends on discovery and feasibility. |
| Candidate customer segments | Hypothesis | Research candidates; one or more to be prioritised. |
| Ideal customer profile and size bands | Hypothesis | Placeholders requiring validation. |
| Five customer workflows | Hypothesis | Directionality, priority and value unvalidated. |
| MVP scope | Proposal | Pending discovery; TallyPrime inclusion is a key open decision. |
| Pricing model and price points | Open question | No pricing decisions made. |
| Technical feasibility of connectors and local agent | Open question | Requires spikes in P2/P4. |
| Customer evidence | None yet | Discovery (P0) has not produced recorded validation. |
