# Project Management

Run AI-native project boards, cycles, milestones, dependency timelines, and approval-governed rescheduling inside FDBase with full isolation.

## What it does
- Organizes boards, WBS hierarchies, kanban columns, SVG Gantt timelines, cycles, and milestones in one lightweight workspace.
- Captures action items from meeting minutes into a human-reviewed triage inbox before adding them to active boards.
- Detects dependency cycles and schedule risks, proposing governed reschedules through FDBase Approvals and exporting RFC 5545 `.ics` calendars.

## Setup
1. Open **Settings → Store** in FDBase and install **Project Management**.
2. Enable the plugin for the spaces where your team manages projects; FDBase automatically provisions the isolated `app_pm` database schema.
3. Open **Projects** from the workspace sidebar to create your first board or migrate existing issues.

## Permissions & Network
- **Network access**: Fully local with zero outbound internet access (`egressDomains: []`).
- **Data safety**: Runs in an isolated non-root process with its own `app_pm` PostgreSQL schema, role-based private board checks, sensitive cost masking, and approval-gated rescheduling.
