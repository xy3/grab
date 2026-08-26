(() => {
  'use strict';

  const urlForm = document.getElementById('url-form');
  const urlInput = document.getElementById('url');
  const urlError = document.getElementById('url-error');

  const info = document.getElementById('info');
  const infoThumb = document.getElementById('info-thumb');
  const infoTitle = document.getElementById('info-title');
  const infoLive = document.getElementById('info-live');
  const liveNote = document.getElementById('live-note');

  const trimOn = document.getElementById('trim-on');
  const trimFields = document.getElementById('trim-fields');
  const trimStart = document.getElementById('trim-start');
  const trimEnd = document.getElementById('trim-end');

  const btnMp3 = document.getElementById('btn-mp3');
  const btnMp4 = document.getElementById('btn-mp4');

  const jobsEl = document.getElementById('jobs');

  let current = null; // { url, live_status }

  function showError(msg) {
    urlError.textContent = msg;
    urlError.hidden = !msg;
  }

  function fmtDuration(sec) {
    if (!sec || sec <= 0) return '';
    sec = Math.round(sec);
    const h = Math.floor(sec / 3600);
    const m = Math.floor((sec % 3600) / 60);
    const s = sec % 60;
    const pad = n => String(n).padStart(2, '0');
    return h > 0 ? `${h}:${pad(m)}:${pad(s)}` : `${m}:${pad(s)}`;
  }

  urlForm.addEventListener('submit', async (e) => {
    e.preventDefault();
    showError('');
    info.hidden = true;
    const url = urlInput.value.trim();
    if (!url) return;

    const submitBtn = urlForm.querySelector('button');
    submitBtn.disabled = true;
    try {
      const res = await fetch('/api/info', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ url }),
      });
      const data = await res.json();
      if (!res.ok) {
        showError(data.error || 'could not read that video');
        return;
      }
      if (data.live_status === 'is_upcoming') {
        showError("this hasn't started broadcasting yet");
        return;
      }

      current = { url, live_status: data.live_status };

      infoThumb.src = data.thumbnail || '';
      infoThumb.style.visibility = data.thumbnail ? 'visible' : 'hidden';
      const dur = fmtDuration(data.duration);
      infoTitle.textContent = data.title + (dur ? ` (${dur})` : '');

      const isLive = data.live_status === 'is_live';
      infoLive.hidden = !isLive;
      infoLive.textContent = isLive ? 'LIVE NOW' : '';
      liveNote.hidden = !isLive;

      trimOn.checked = false;
      trimOn.disabled = false;
      trimFields.hidden = true;

      info.hidden = false;
    } catch (err) {
      showError('request failed: ' + err.message);
    } finally {
      submitBtn.disabled = false;
    }
  });

  trimOn.addEventListener('change', () => {
    trimFields.hidden = !trimOn.checked;
  });

  async function startDownload(format) {
    if (!current) return;
    showError('');

    let start = '', end = '';
    if (trimOn.checked) {
      start = trimStart.value.trim();
      end = trimEnd.value.trim();
      if (current.live_status === 'is_live' && (!start || !end)) {
        showError('still live — a start and end time are both required');
        return;
      }
    }

    btnMp3.disabled = true;
    btnMp4.disabled = true;
    try {
      const res = await fetch('/api/jobs', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ url: current.url, format, start, end }),
      });
      const data = await res.json();
      if (!res.ok) {
        showError(data.error || 'could not start download');
        return;
      }
      addJobCard(data.id, format);
    } catch (err) {
      showError('request failed: ' + err.message);
    } finally {
      btnMp3.disabled = false;
      btnMp4.disabled = false;
    }
  }

  btnMp3.addEventListener('click', () => startDownload('mp3'));
  btnMp4.addEventListener('click', () => startDownload('mp4'));

  function addJobCard(id, format) {
    const card = document.createElement('div');
    card.className = 'job card';
    card.innerHTML = `
      <div class="job-head">
        <span class="job-format">${format.toUpperCase()}</span>
        <span class="job-status">queued&hellip;</span>
      </div>
      <div class="job-bar"><div class="job-bar-fill" style="width:0%"></div></div>
    `;
    jobsEl.prepend(card);

    const statusEl = card.querySelector('.job-status');
    const barFill = card.querySelector('.job-bar-fill');

    const poll = async () => {
      let data;
      try {
        const res = await fetch(`/api/jobs/${id}`);
        data = await res.json();
        if (!res.ok) throw new Error(data.error || 'lost track of this job');
      } catch (err) {
        statusEl.textContent = 'error: ' + err.message;
        card.classList.add('job-failed');
        return;
      }

      if (data.status === 'failed') {
        statusEl.textContent = 'failed: ' + (data.error || 'unknown error');
        card.classList.add('job-failed');
        return;
      }
      if (data.status === 'done') {
        barFill.style.width = '100%';
        statusEl.innerHTML = `<a href="/dl/${id}" class="job-link">Download ${data.filename}</a>`;
        card.classList.add('job-done');
        return;
      }

      const pct = Math.max(0, Math.min(100, data.progress || 0));
      barFill.style.width = pct + '%';
      statusEl.textContent = data.status === 'running'
        ? `${pct.toFixed(0)}%`
        : 'queued…';
      setTimeout(poll, 1500);
    };
    poll();
  }
})();
