<script lang="ts">
	import PrivacyNotice from '$lib/components/common/PrivacyNotice.svelte';
</script>

<p><a href="/docs">← Documentation index</a></p>
<h1>Community Node Setup (cordova-node)</h1>

<PrivacyNotice compact />

<div class="card">
	<h2>Availability Notice</h2>
	<p>
		Prebuilt signed node release bundles are published by the repository tag release workflow (<code>node-release.yml</code>).
		Where prebuilt downloads are not yet published for your platform, build directly from source inside <code>node/</code> using Rust.
	</p>
</div>

<div class="card">
	<h2>Build from Source (Linux, macOS, Windows)</h2>
	<h3>Linux / macOS</h3>
	<pre class="mono">cd node
cargo build --release --locked
./target/release/cordova-node --version</pre>

	<h3>Windows (PowerShell)</h3>
	<pre class="mono">cd node
cargo build --release --locked
.\target\release\cordova-node.exe --version</pre>
</div>

<div class="card">
	<h2>Enrollment, Running &amp; Proxy Routing</h2>
	<ol>
		<li>
			<strong>Start enrollment login:</strong>
			<pre class="mono">cordova-node login --server https://localhost:8443 --name my-node</pre>
		</li>
		<li>
			<strong>Approve device code:</strong> Open <a href="/dashboard/nodes">Dashboard → Nodes</a> while signed in and enter the displayed <code>XXXX-XXXX</code> code.
			Credentials are saved via the OS keyring or strict <code>0600</code> local config.
		</li>
		<li>
			<strong>Optional remote-DNS proxy (fail-closed):</strong> Pass <code>--proxy socks5h://127.0.0.1:9050</code>. Plain <code>socks5://</code> (local DNS leak) and HTTP proxies are rejected; DNS resolves strictly on the proxy side with no direct fallback.
		</li>
		<li>
			<strong>Run the worker:</strong>
			<pre class="mono">cordova-node run --foreground</pre>
		</li>
		<li>
			<strong>Clean shutdown:</strong> Send <code>SIGINT</code> or <code>SIGTERM</code>; the node sends <code>goodbye</code>, drains active slots, clears llama.cpp slots, and terminates child processes cleanly.
		</li>
	</ol>
</div>
