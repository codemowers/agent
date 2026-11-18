const tail = text => {
  const bytes = Buffer.from(text);
  return bytes.length <= 8000 ? text : bytes.subarray(bytes.length - 8000).toString('utf8').replace(/^\uFFFD+/, '');
};

// CLI JSON events contain completed parts. The native server's event feed also
// contains text deltas. Retain only the main session's assistant parts, without
// duplicating deltas when the final part snapshot arrives.
export function openCodeView(sessionID) {
  const roles = new Map(), parts = new Map();
  const snapshot = () => ({sessionID,
    text: tail([...parts.values()].filter(part => part.type === 'text').map(part => part.text).join('\n\n')),
    thinking: tail([...parts.values()].filter(part => part.type === 'reasoning').map(part => part.text).join('\n\n'))});
  const part = value => {
    if (!value?.id || !['text', 'reasoning'].includes(value.type)) return;
    parts.set(value.id, {type: value.type, text: tail(value.text || '')});
    while (parts.size > 64) parts.delete(parts.keys().next().value);
    return snapshot();
  };
  return {
    // Native CLI completion events have already been scoped to its session.
    complete(value) {
      if (value?.sessionID && sessionID && value.sessionID !== sessionID) return;
      if (!sessionID && value?.sessionID) sessionID = value.sessionID;
      return part(value);
    },
    update(event) {
      const props = event?.properties || {};
      if (event.type === 'session.created' && !sessionID && !props.info?.parentID) {
        sessionID = props.info?.id;
        return sessionID ? snapshot() : undefined;
      }
      if (event.type === 'message.updated') {
        const info = props.info;
        if ((info?.sessionID || props.sessionID) !== sessionID || !info?.id) return;
        roles.set(info.id, info.role);
        while (roles.size > 256) roles.delete(roles.keys().next().value);
        return;
      }
      if (event.type === 'message.part.updated') {
        const value = props.part;
        if (!sessionID || value?.sessionID !== sessionID || roles.get(value.messageID) !== 'assistant') return;
        if (value.type === 'tool') return {...snapshot(), tool: value};
        return part(value);
      }
      if (event.type === 'message.part.delta') {
        if (!sessionID || props.sessionID !== sessionID || roles.get(props.messageID) !== 'assistant' || props.field !== 'text' || typeof props.delta !== 'string') return;
        const value = parts.get(props.partID);
        if (!value) return;
        value.text = tail(value.text + props.delta);
        return snapshot();
      }
    },
  };
}

