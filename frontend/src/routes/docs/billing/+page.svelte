<script lang="ts">
	import PrivacyNotice from '$lib/components/common/PrivacyNotice.svelte';
</script>

<p><a href="/docs">← Documentation index</a></p>
<h1>Billing, Piconero Precision &amp; Payout Policy</h1>

<PrivacyNotice compact />

<div class="card">
	<h2>Piconero Accounting</h2>
	<ul>
		<li><strong>Units:</strong> All monetary math uses exact integer piconero (<code>1 XMR = 10^12 piconero</code>), formatted strictly via string and BigInt operations.</li>
		<li><strong>Rates for <code>cordova-chat-small-v1</code>:</strong> Input <code>10,000,000,000</code> piconero per 1M tokens (<code>0.01 XMR</code>); output <code>20,000,000,000</code> piconero per 1M tokens (<code>0.02 XMR</code>).</li>
		<li><strong>Reservation &amp; Settlement:</strong> Before dispatching to a node, the maximum worst-case cost is reserved. Upon completion, actual token cost is settled, unspent reserve refunds immediately, and <code>80%</code> (<code>8000 bps</code>) credits the node owner as pending earnings.</li>
		<li><strong>Failures &amp; Cancellations:</strong> If a node fails before the first accepted output delta, your full reservation is refunded. Client SSE disconnects settle generated output tokens up to disconnect.</li>
		<li><strong>Unverified tokenization mode:</strong> Requests served without verified C9 tokenization are marked <code>billable: false</code> (<code>0</code> piconero charged).</li>
	</ul>
</div>

<div class="card">
	<h2>Deposits, Maturity &amp; Payouts</h2>
	<ul>
		<li><strong>Stable deposit address:</strong> Each account receives one deterministic subaddress; never rotate or reuse another account's address. Credits apply after <code>10 confirmations</code>.</li>
		<li><strong>Owner earnings maturity:</strong> Settled owner earnings mature after <code>24 hours</code> (extended to at least <code>7 days</code> if placed under a fraud audit hold).</li>
		<li><strong>Automatic payout batches:</strong> Scheduled every <code>6 hours UTC</code> when mature earnings reach the configured threshold (<code>0.05 XMR</code> default) and no <code>24-hour</code> payout address cooldown is active.</li>
		<li><strong>Network fees:</strong> On-chain Monero transaction fees are borne out of the payout flow per platform fee policy without silent rounding.</li>
		<li><strong>Reconciliation delays:</strong> If wallet broadcast status is ambiguous, the payout shows <strong>Under reconciliation</strong> until chain state is verified; no manual retry button can trigger duplicate sends.</li>
	</ul>
</div>
