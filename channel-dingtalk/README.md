# DingTalk

Connect FDBase to DingTalk so your team can ask AI questions from live business data and approve requests right inside chat.

## What it does
- Mention the AI assistant in DingTalk group chats or direct messages to look up live tables and documents.
- Receive interactive approval cards for high-impact changes such as pricing or payouts and approve in one tap.
- Shared group replies only draw from records every participant is allowed to see.

## Setup
1. Create an enterprise app in the DingTalk Open Platform and copy its `AppKey` and `AppSecret`.
2. Open **Settings → Store** in FDBase, enable **DingTalk**, and paste your credentials.
3. Add the bot to any team chat to start querying and approving.

## Permissions & Network
- **Network access**: Only connects to `oapi.dingtalk.com` and `api.dingtalk.com`.
- **Data safety**: Credentials stay encrypted inside your own FDBase server.
