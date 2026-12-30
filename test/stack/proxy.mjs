// The way a browser reaches the stack: its addresses exist in no DNS, and a
// proxy is the one thing every browser takes without changing this computer.
// It leads to the stack and nowhere else.
import { createServer } from 'node:http';
import { connect } from 'node:net';
import { hosts } from './containers.mjs';

/** Starts the proxy to the stack at `port`, and returns its address. */
export async function startProxy(port) {
  const known = Object.values(hosts).map((host) => `${host}:443`);
  const proxy = createServer((_, answer) => answer.writeHead(403).end());
  proxy.on('connect', (asked, browser, first) => {
    browser.on('error', () => {});
    if (!known.includes(asked.url)) {
      browser.end('HTTP/1.1 403 Forbidden\r\n\r\n');
      return;
    }
    const stack = connect(port, '127.0.0.1', () => {
      browser.write('HTTP/1.1 200 OK\r\n\r\n');
      stack.write(first);
      stack.pipe(browser).pipe(stack);
    });
    stack.on('error', () => browser.destroy());
    browser.on('close', () => stack.destroy());
  });
  await new Promise((resolve) => proxy.listen(0, '127.0.0.1', resolve));
  return {
    address: `http://127.0.0.1:${proxy.address().port}`,
    stop: () => {
      proxy.close();
      proxy.closeAllConnections();
    },
  };
}
