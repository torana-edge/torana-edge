globalThis.ToranaApproval = (() => {
  let active = false;
  const modelSharing = 'The plugin chooses what to send to the selected provider. Calls may include private conversation text, tool output and tool definitions. A remote provider receives that data and may charge for each call.';

  function modelDestination(binding, providers) {
    if (!binding.provider) return 'Choose a provider already configured in Settings.';
    const provider = providers?.[binding.provider];
    let origin = 'address unavailable, check Settings';
    // Display only the origin. Provider URLs can carry credentials, private
    // paths and query parameters. Never copy them into the approval dialog.
    try {
      const url = new URL(provider?.url);
      if (url.protocol === 'https:' || url.protocol === 'http:') origin = url.origin;
    } catch { /* Keep the generic fallback for an unavailable address. */ }
    const model = binding.model?.trim() || provider?.default_model?.trim();
    return `${binding.provider} (${origin}) · ${model || 'provider default model'}`;
  }

  function element(tag, text, className) {
    const node = document.createElement(tag);
    if (text) node.textContent = text;
    if (className) node.className = className;
    return node;
  }
  async function confirm(review) {
    if (active) return false;
    active = true;
    const previousFocus = document.activeElement;
    const dialog = element('dialog', '', 'approval-dialog');
    dialog.setAttribute('aria-labelledby', 'approval-title');
    dialog.setAttribute('aria-describedby', 'approval-description');
    const title = element('h2', `Enable ${review.name}?`);
    title.id = 'approval-title';
    const description = element('p', 'Review the access you are granting to this installed plugin. Approval and enablement are saved together.');
    description.id = 'approval-description';
    dialog.append(title, description);
    const models = Object.entries(review.resources.model_services || {});
    if (models.length) {
      dialog.appendChild(element('strong', 'Model data sharing'));
      dialog.appendChild(element('p', modelSharing));
      const destinations = element('ul', '', 'approval-access');
      for (const [slot, binding] of models) {
        const destination = review.modelDestinations?.[slot] || modelDestination(binding);
        destinations.appendChild(element('li', `${slot} → ${destination} · up to ${binding.max_input_bytes.toLocaleString()} input bytes per call`));
      }
      dialog.appendChild(destinations);
    }
    const access = element('ul', '', 'approval-access');
    const permissions = review.permissions;
    for (const permission of permissions) {
      const description = review.permissionDetails?.find(item => item.name === permission)?.description;
      access.appendChild(element('li', description ? `${description} (${permission})` : permission));
    }
    if (!permissions.length) access.appendChild(element('li', 'No capability grants requested.'));
    dialog.appendChild(access);
    const resources = element('ul', '', 'approval-access');
    for (const [path, grant] of Object.entries(review.resources.files || {})) {
      resources.appendChild(element('li', `${path}: ${grant.max_bytes.toLocaleString()} bytes per file, up to ${grant.retained_files} retained rotations in addition to the current file.`));
    }
    for (const [group, label] of [['credentials', 'Credentials'], ['http_endpoints', 'HTTP endpoints'], ['pricing_resources', 'Pricing resources'], ['prompt_cache_policies', 'Prompt-cache policies']]) {
      const names = Object.keys(review.resources[group] || {});
      if (names.length) resources.appendChild(element('li', `${label}: ${names.join(', ')}. Review their exact bindings and limits below.`));
    }
    if (resources.childElementCount) dialog.appendChild(resources);
    dialog.appendChild(element('p', review.failureMode === 'block'
      ? 'If the plugin fails, Torana blocks the request.'
      : 'If the plugin fails, Torana passes the request through without that plugin’s changes.'));
    const details = element('details', '', 'approval-details');
    details.appendChild(element('summary', 'Technical details'));
    details.appendChild(element('p', 'All requested permissions are granted together. A changed bundle needs approval again.'));
    details.appendChild(element('pre', JSON.stringify({digest: review.digest, permissions, ...review.resources}, null, 2), 'mono'));
    if (review.requirements || review.conflicts) details.appendChild(element('pre', review.requirements + review.conflicts));
    dialog.appendChild(details);
    const actions = element('div', '', 'inline-actions approval-actions');
    const cancel = element('button', 'Cancel', 'btn'); cancel.type = 'button';
    const approve = element('button', 'Approve and enable', 'btn btn-primary'); approve.type = 'button';
    actions.append(cancel, approve); dialog.appendChild(actions);
    document.body.appendChild(dialog);
    try {
      return await new Promise(resolve => {
        let accepted = false;
        cancel.addEventListener('click', () => dialog.close());
        approve.addEventListener('click', () => { accepted = true; dialog.close(); });
        dialog.addEventListener('click', event => {
          if (event.target !== dialog) return;
          const bounds = dialog.getBoundingClientRect();
          if (event.clientX < bounds.left || event.clientX > bounds.right || event.clientY < bounds.top || event.clientY > bounds.bottom) dialog.close();
        });
        dialog.addEventListener('close', () => resolve(accepted), {once: true});
        dialog.showModal();
        details.querySelector('summary').focus();
      });
    } finally {
      dialog.remove(); active = false;
      if (previousFocus?.isConnected) previousFocus.focus({preventScroll: true});
    }
  }
  return {confirm, modelSharing, modelDestination};
})();
