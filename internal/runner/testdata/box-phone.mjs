import assert from "node:assert/strict"
import { createRequire } from "node:module"

const require = createRequire(process.argv[2])
const { DaemonClient } = await import(require.resolve("@getpaseo/client/internal/daemon-client"))
const client = new DaemonClient({
    url: process.argv[3], clientId: "viewer", clientType: "mobile", reconnect: { enabled: false }
})
let step = "connect"
setTimeout(() => { throw Error("timeout during " + step) }, 15000)
await client.connect()
step = "workspaces"
const { entries: workspaces } = await client.fetchWorkspaces({})
assert.equal(workspaces.length, 1)
const workspace = workspaces[0]
assert.ok(workspace.projectId)
step = "agents"
const { entries } = await client.fetchAgents({})
assert.equal(entries.length, 1)
const { agent, project } = entries[0]
assert.equal(agent.id, "box-1/worker")
assert.equal(agent.workspaceId, workspace.id)
assert.equal(project.projectKey, workspace.projectId)
step = "agent"
const one = await client.fetchAgent({ agentId: agent.id })
assert.equal(one.agent.id, agent.id)
assert.deepEqual(one.project, project)
step = "timeline"
const history = await client.fetchAgentTimeline(agent.id)
assert.equal(history.epoch, "e1")
assert.equal(history.entries[0].item.text, "previous")
step = "stream"
await new Promise((resolve, reject) => {
    client.subscribeAgentTimeline(agent.id, message => {
        if (message.type === "agent.timeline.error") reject(message.payload.error)
        if (message.type === "agent_stream" && message.payload.agentId === agent.id &&
            message.payload.event.item.text === "working") resolve()
    })
})
step = "write refusal"
await assert.rejects(client.sendAgentMessage(agent.id, "write"), /read-only box viewer/)
process.exit(0)
