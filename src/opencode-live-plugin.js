// The native CLI prints text only when a part completes. Its event hook also
// sees partial parts and deltas. Write those to the existing private stdout
// pipe, whose lifetime is exactly the CLI's lifetime.
export default async function agentLive(_input, {write = line => process.stdout.write(line)} = {}) {
  const assistants = new Set();
  return {event: async ({event}) => {
    const props = event.properties || {};
    let properties;
    if (event.type === 'session.created') {
      properties = {info: {id: props.info?.id, parentID: props.info?.parentID}};
    } else if (event.type === 'message.updated') {
      const info = props.info;
      if (!info?.id) return;
      if (info.role === 'assistant') assistants.add(info.id);
      while (assistants.size > 256) assistants.delete(assistants.values().next().value);
      properties = {info: {id: info.id, role: info.role, sessionID: info.sessionID || props.sessionID}};
    } else if (event.type === 'message.part.updated') {
      const part = props.part;
      if (!assistants.has(part?.messageID) || !['text', 'reasoning', 'tool'].includes(part.type)) return;
      properties = {part: {id: part.id, sessionID: part.sessionID, messageID: part.messageID, type: part.type,
        ...(part.type === 'tool' ? {tool: part.tool, state: {status: part.state?.status, input: part.state?.input}}
          : {text: part.text})}};
    } else if (event.type === 'message.part.delta') {
      if (!assistants.has(props.messageID) || props.field !== 'text') return;
      properties = {sessionID: props.sessionID, messageID: props.messageID, partID: props.partID,
        field: 'text', delta: props.delta};
    } else return;
    write(`${JSON.stringify({type: 'agent_live', event: {type: event.type, properties}})}\n`);
  }};
}
