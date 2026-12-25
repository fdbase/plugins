# Microsoft Teams

Integrate FDBase with Microsoft Teams so Microsoft 365 teams can query live records and complete approvals right inside Teams.

## What it does
- Look up orders, customers, and internal docs directly from Teams chats and channels.
- Receive interactive approval cards and sign off in one click with full history.
- Enforces company role permissions and hides sensitive fields automatically.

## Setup
1. Register a bot in Azure / Teams Developer Portal and copy its `App ID` and `App Password`.
2. Open **Settings → Store** in FDBase, enable **Microsoft Teams**, and enter your credentials.
3. Add the app to your Teams workspace.

## Permissions & Network
- **Network access**: Only connects to `login.microsoftonline.com`, `smba.trafficmanager.net`, and `api.botframework.com`.
- **Data safety**: Credentials stay encrypted on your own server.
