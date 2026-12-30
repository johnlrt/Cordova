<p><a href="/docs">← Documentation index</a></p>
<h1>Troubleshooting &amp; Safe Error Codes</h1>

<div class="card">
	<h2>Common HTTP &amp; API Errors</h2>
	<!-- svelte-ignore a11y_no_noninteractive_tabindex -->
	<div class="table-wrap" role="region" aria-label="Common HTTP and API errors table" tabindex="0">
		<table>
			<thead>
				<tr>
					<th>HTTP / Code</th>
					<th>Meaning &amp; Resolution</th>
				</tr>
			</thead>
			<tbody>
				<tr>
					<td><code>404 model_not_found</code></td>
					<td>The requested <code>model</code> slug is not in <code>GET /v1/models</code>. Check exact slug spelling (e.g. <code>cordova-chat-small-v1</code>).</td>
				</tr>
				<tr>
					<td><code>503 model_warming</code></td>
					<td>A node has the model artifact on disk or is loading/downloading it. Retry after the <code>Retry-After</code> delay.</td>
				</tr>
				<tr>
					<td><code>503 no_capacity</code></td>
					<td>No connected online node currently has free capacity slots for that model.</td>
				</tr>
				<tr>
					<td><code>402 insufficient_funds</code></td>
					<td>Available XMR balance is below the request reservation cost. Fund your deposit subaddress on <a href="/dashboard/billing">Billing</a>.</td>
				</tr>
				<tr>
					<td><code>429 spend_cap_exceeded</code></td>
					<td>The API key reached its UTC daily XMR spend cap.</td>
				</tr>
				<tr>
					<td><code>429 rate_limited</code></td>
					<td>Request or concurrency limit exceeded; honor the response <code>Retry-After</code> header before retrying.</td>
				</tr>
				<tr>
					<td><code>401 unauthenticated</code> / expired key</td>
					<td>Your key was revoked, malformed, or your session expired. Mint a new API key or sign in again.</td>
				</tr>
				<tr>
					<td><code>403 csrf_failed</code></td>
					<td>Missing or mismatched <code>X-CSRF-Token</code> header or untrusted <code>Origin</code> on cookie-authenticated mutation.</td>
				</tr>
				<tr>
					<td><code>502 / 504 node_failed / timeout</code></td>
					<td>Serving node stalled (>5s accept or >15s stream idle) or returned an internal error. Unused reservations refund automatically; look up outcome via <code>GET /api/requests/&#123;id&#125;</code>.</td>
				</tr>
			</tbody>
		</table>
	</div>
</div>

<div class="card">
	<h2>WebSocket, Proxy &amp; Payout Issues</h2>
	<ul>
		<li><strong>Dashboard live indicator shows reconnecting/polling:</strong> Ensure WebSocket upgrades to <code>/api/live</code> are permitted by your corporate firewall; 30-second REST polling keeps account data fresh automatically.</li>
		<li><strong>Node proxy DNS failure:</strong> Ensure your proxy supports remote DNS resolution (<code>socks5h://host:port</code>). Plain <code>socks5://</code> is blocked to avoid DNS leaks.</li>
		<li><strong>Payout status is "Under reconciliation":</strong> The isolated payment writer is verifying wallet RPC broadcast state before advancing to <code>broadcast</code> or safely failing. Do not attempt duplicate configuration changes while a batch settles.</li>
	</ul>
</div>
