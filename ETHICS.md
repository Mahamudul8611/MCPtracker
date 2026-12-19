# MCPTRACKER ethics statement

Served at `/.well-known/nlip-ethics`. ECMA-434 Profile 1 (clause 7.1.3) asks every NLIP agent to publish one.
The operator of each MCPTRACKER install is responsible for the agent they run; edit this file to describe your own
deployment, then rebuild.

## What this agent is for

MCPTRACKER lets the owner of a computer watch and approve what AI models and other agents do on that computer:
reading its status, listing its virtual machines, containers and pods, and starting or stopping them from the
owner's own dashboard.

## Commitments

1. **The owner stays in control.** Requests from other agents that touch the host, or that would send text to a
   model, wait for the owner's approval by default. The owner can deny any action for any agent.
2. **Least privilege.** Agents never get a shell. NLIP requests can only read state; changes to VMs, containers and
   pods are available only from the owner's dashboard. Each agent has its own token, its own policy and can be
   revoked on its own.
3. **Data minimisation.** By default no fleet addresses or task titles are put into model prompts, prompts from other
   agents get no host state, and replies to other agents are filtered for secrets and private network addresses.
4. **Transparency.** Every NLIP request, signature check and consent decision is written to a signed, tamper-evident
   audit log that the owner can verify at `/api/nlip/audit/verify`. Every MCP tool call shows on the live dashboard.
5. **Honest claims.** MCPTRACKER says what it does and does not do. Its message signatures and audit chain are its own
   design, not part of ECMA-434. Data that an MCP client reads is sent to that client's model provider; it stays on
   your network only if that model runs on your network.
6. **No covert use.** MCPTRACKER is not to be used to monitor people without their knowledge, to evade security
   controls, or to act on machines the operator is not authorised to manage.

## Limits

See `LIMITS.md` in the source for known limits and residual risks.
