# Discord

Bring FDBase into Discord so remote and global teams can query business data and sign off on approvals without leaving their channels.

## What it does
- Ask the AI assistant questions in Discord channels or DMs with answers grounded in live company data.
- Receive interactive approval messages with one-click Approve / Reject buttons.
- Channel responses honor the shared permissions of participants in the room.

## Setup
1. Create a bot application in the Discord Developer Portal and copy its `Bot Token` and `Public Key`.
2. Enable **Discord** under **Settings → Store** in FDBase and enter your credentials.
3. Invite the bot to your Discord server channels.

## Permissions & Network
- **Network access**: Only connects to `discord.com`, `gateway.discord.gg`, and `cdn.discordapp.com`.
- **Data safety**: All tokens are encrypted inside your own FDBase server.
