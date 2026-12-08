// A client transport for examples/transport: a fake server that lives in
// the page. It carries sip's messages, the same bytes a WebSocket would carry,
// and answers them itself, so the browser suite can tell which transport
// carried a session by what came back.
//
// Typed input is echoed, and Enter answers "got " and the line. A resize is
// kept, and so is every message type sent. With ?fail in the page URL, start
// fails, which is how the suite proves that sip falls back to its own
// transports.
//
// window.__echoTransport is for the suite. A real module keeps its state to
// itself: it sees every byte of the session both ways.

const MSG_INPUT = 0x30;
const MSG_OUTPUT = 0x31;
const MSG_RESIZE = 0x32;

const state = { starts: 0, types: [], resizes: [], ctx: null, line: '', drop: () => {} };
window.__echoTransport = state;

const encoder = new TextEncoder();
const decoder = new TextDecoder();

export default function transport(ctx) {
    let sink = null;
    const output = (text) => {
        if (!sink) return;
        const body = encoder.encode(text);
        const msg = new Uint8Array(body.length + 1);
        msg[0] = MSG_OUTPUT;
        msg.set(body, 1);
        sink.data(msg);
    };
    return {
        name: 'echo',
        async start(s) {
            state.starts++;
            state.ctx = {
                keys: Object.keys(ctx).sort(),
                size: ctx.size(),
                wsUrl: ctx.urls && ctx.urls.wsUrl,
            };
            if (new URLSearchParams(location.search).has('fail')) {
                throw new Error('the echo transport is off for this page');
            }
            sink = s;
            state.drop = () => {
                const was = sink;
                sink = null;
                if (was) was.closed(new Error('the echo transport dropped'));
            };
            setTimeout(() => output('echo transport ' + state.starts + '\r\n'), 0);
        },
        send(msg) {
            state.types.push(String.fromCharCode(msg[0]));
            const body = decoder.decode(msg.subarray(1));
            if (msg[0] === MSG_RESIZE) {
                state.resizes.push(JSON.parse(body));
            } else if (msg[0] === MSG_INPUT) {
                for (const ch of body) {
                    if (ch === '\r') {
                        output('\r\ngot ' + state.line + '\r\n');
                        state.line = '';
                    } else {
                        state.line += ch;
                        output(ch);
                    }
                }
            }
        },
        close() {
            sink = null;
        },
    };
}
