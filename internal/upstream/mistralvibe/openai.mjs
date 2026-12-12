function blocks(content) {
  if (typeof content === 'string') return [{type:'text', text:content}]
  return (content || []).map(part => {
    if (part.type === 'text') return part
    if (part.type === 'image') return part
    const url = typeof part.image_url === 'string' ? part.image_url : part.image_url?.url ?? part.url
    const match = /^data:(image\/[^;,]+);base64,(.+)$/is.exec(url || '')
    if (part.type === 'image_url' || part.type === 'input_image') {
      if (!match) throw new Error('Mistral Vibe requires an inline base64 image data URL')
      return {type:'image', source:{type:'base64', media_type:match[1], data:match[2]}}
    }
    throw new Error(`unsupported Vibe input: ${part.type}`)
  })
}

export function validateImages(messages) {
  function check(parts) {
    if (!Array.isArray(parts)) return
    for (const part of parts) {
      if (part?.type === 'tool_result') check(part.content)
      if (part?.type === 'image' && (part.source?.type !== 'base64' || typeof part.source.data !== 'string' || !part.source.data.trim())) {
        throw new Error('Mistral Vibe requires inline base64 images')
      }
    }
  }
  if (Array.isArray(messages)) for (const message of messages) check(message?.content)
}
export function chatBody(body) {
  const system = [], messages = []
  for (const m of body.messages || []) {
    if (m.role === 'system' || m.role === 'developer') { system.push(...blocks(m.content)); continue }
    if (m.role === 'tool') {
      const result = {type:'tool_result', tool_use_id:m.tool_call_id, content:blocks(m.content)}
      const previous = messages.at(-1)
      if (previous?.role === 'user' && previous.content.at(-1)?.type === 'tool_result') previous.content.push(result)
      else messages.push({role:'user', content:[result]})
      continue
    }
    const content = blocks(m.content)
    for (const call of m.tool_calls || []) content.push({type:'tool_use', id:call.id, name:call.function.name, input:JSON.parse(call.function.arguments || '{}')})
    messages.push({role:m.role, content})
  }
  return {...body, stream:true, system, messages, tools:body.tools?.map(({function:f}) => ({name:f.name, description:f.description, input_schema:f.parameters})), thinking:body.thinking ?? (body.reasoning_effort && body.reasoning_effort !== 'none' ? {type:'enabled'} : undefined)}
}

export async function* chatStream(response, model) {
  let id, pending = '', toolIndex = -1
  const chunk = (delta, finish_reason = null, usage) => `data: ${JSON.stringify({id, model, object:'chat.completion.chunk', choices:[{index:0, delta, finish_reason}], usage})}\n\n`
  for await (const text of response.body.pipeThrough(new TextDecoderStream())) {
    pending += text
    let end
    while ((end = pending.indexOf('\n\n')) >= 0) {
      const data = pending.slice(0,end).split('\n').find(l => l.startsWith('data: '))
      pending = pending.slice(end+2)
      if (!data) continue
      const e = JSON.parse(data.slice(6)), d = e.delta
      switch(e.type) {
      case 'message_start': id = e.message.id; yield chunk({role:'assistant'}); break
      case 'content_block_start':
        if (e.content_block.type === 'tool_use') yield chunk({tool_calls:[{index:++toolIndex, id:e.content_block.id, type:'function', function:{name:e.content_block.name, arguments:''}}]})
        break
      case 'content_block_delta':
        if (d.type === 'text_delta') yield chunk({content:d.text})
        if (d.type === 'thinking_delta') yield chunk({reasoning_content:d.thinking})
        if (d.type === 'input_json_delta') yield chunk({tool_calls:[{index:toolIndex,function:{arguments:d.partial_json}}]})
        break
      case 'message_delta': {
        const u = e.usage, input = u.input_tokens + u.cache_read_input_tokens + u.cache_creation_input_tokens
        yield chunk({}, ({tool_use:'tool_calls',max_tokens:'length',refusal:'content_filter'})[d.stop_reason] || 'stop', {prompt_tokens:input, completion_tokens:u.output_tokens, total_tokens:input+u.output_tokens, prompt_tokens_details:{cached_tokens:u.cache_read_input_tokens}})
        break
      }
      case 'error': yield `data: ${JSON.stringify({error:e.error})}\n\n`; return
      case 'message_stop': yield 'data: [DONE]\n\n'; return
      }
    }
  }
  throw new Error('Vibe stream ended before message_stop')
}
