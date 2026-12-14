;;; sidekick-vibe.el --- Mistral Vibe agent for sidekick -*- lexical-binding: t; -*-

;; Maintainer: Sylvain Ribstein <sylvain.ribstein@gmail.com>

;; This Source Code Form is subject to the terms of the Mozilla Public
;; License, v. 2.0. If a copy of the MPL was not distributed with this
;; file, You can obtain one at https://mozilla.org/MPL/2.0/.

;; Drives Mistral Vibe instead of claude when `sidekick-agent' is `vibe'.
;; Vibe ships `vibe-acp', an Agent Client Protocol server speaking
;; newline-delimited JSON-RPC over stdio:
;;
;;   emacs --(stdin: session/prompt)--> vibe-acp --(MCP over http)--> sidekick
;;         <--(stdout: session/update)--                                  |
;;         <------------------------ buffer edits -----------------------+
;;
;; The sidekick MCP server is handed to vibe in `session/new', so nothing is
;; written to ~/.vibe.  There is no monitor loop either: `sidekick-notify'
;; becomes a prompt sent straight to vibe.  How to behave is said once, in the
;; first prompt of the session (ACP has no system prompt), with the rules of
;; the plugin's /emacs:monitor command, so both agents follow the same ones.
;; Prompts sent while a turn runs wait in a queue, since ACP runs one turn at a
;; time.
;;
;; Vibe's updates render into the same `sidekick-conversation-mode' buffer as
;; a native claude session, with the helpers of `sidekick-render'.

;;; Code:

(require 'json)
(require 'let-alist)
(require 'parse-time)
(require 'seq)
(require 'subr-x)
(require 'sidekick-render)

(defcustom sidekick-vibe-command '("vibe-acp")
  "Command line starting Mistral Vibe's ACP server."
  :type '(repeat string)
  :group 'sidekick)

(defcustom sidekick-vibe-permission 'ask
  "How to answer vibe's requests to run a tool that is not sidekick's.
Calls to the sidekick MCP tools are always allowed: they only touch
buffers the user is looking at.  For vibe's own tools (shell, file
writes, ...), which vibe's approval policy did not already allow:
`ask' asks in the minibuffer, `allow' allows them for the rest of the
session, `deny' rejects them."
  :type '(choice (const :tag "Ask in the minibuffer" ask)
                 (const :tag "Allow" allow)
                 (const :tag "Deny" deny))
  :group 'sidekick)

(defconst sidekick-vibe--monitor-file
  (expand-file-name "../plugins/emacs/commands/monitor.md"
                    (file-name-directory (or load-file-name buffer-file-name)))
  "The /emacs:monitor command of the emacs@sidekick plugin.
Its rules are what vibe is told to follow, so both agents share them.")

(defconst sidekick-vibe--preamble
  "You are driven from Emacs by sidekick. Each time the user pings you, you
are told which buffer needs your attention. Search for the comment starting
with `REQ:` in that buffer, and follow its instruction."
  "What replaces the monitor setup of /emacs:monitor for vibe.
Vibe needs no monitor: each ping arrives as a prompt.")

(defun sidekick-vibe--instructions ()
  "The rules of /emacs:monitor, for vibe.
That is `sidekick-vibe--monitor-file' from its \"Golden rules:\" on,
behind `sidekick-vibe--preamble': what comes before sets up the monitor
loop claude needs and vibe does not."
  (with-temp-buffer
    (insert-file-contents sidekick-vibe--monitor-file)
    (goto-char (point-min))
    (unless (search-forward "Golden rules:" nil t)
      (error "sidekick: no \"Golden rules:\" in %s" sidekick-vibe--monitor-file))
    (concat sidekick-vibe--preamble "\n\n"
            (string-trim (buffer-substring (match-beginning 0) (point-max))))))

(declare-function sidekick--project-name "sidekick" (root))
(defvar sidekick-server-url)

;;; JSON-RPC -------------------------------------------------------------------

(defun sidekick-vibe--send (proc msg)
  "Write MSG, an alist, to PROC as one JSON-RPC line."
  (when (process-live-p proc)
    (process-send-string
     proc (concat (json-serialize `((jsonrpc . "2.0") ,@msg)) "\n"))))

(defun sidekick-vibe--request (proc method params &optional on-result)
  "Send the JSON-RPC request METHOD with PARAMS to PROC.
ON-RESULT, when non-nil, is called with the result once vibe answers.
ON-RESULT is called either way: a failed request must not stall the
turn queue, so it is called with nil when the answer is an error,
which is also reported in the conversation buffer."
  (let ((id (1+ (or (process-get proc 'sidekick-vibe-id) 0))))
    (process-put proc 'sidekick-vibe-id id)
    (puthash id (cons method on-result) (process-get proc 'sidekick-vibe-pending))
    (sidekick-vibe--send proc `((id . ,id) (method . ,method) (params . ,params)))))

(defun sidekick-vibe--filter (proc chunk)
  "Parse the JSON-RPC lines in CHUNK from PROC and handle each.
A trailing partial line waits on PROC for the rest of it."
  (let* ((pending (concat (process-get proc 'sidekick-vibe-partial) chunk))
         (lines (split-string pending "\n")))
    (process-put proc 'sidekick-vibe-partial (car (last lines)))
    (dolist (line (butlast lines))
      (unless (string-blank-p line)
        (let ((msg (condition-case nil
                       (json-parse-string line :object-type 'alist
                                          :array-type 'list :null-object nil
                                          :false-object nil)
                     (error nil))))
          (when (and msg (buffer-live-p (process-buffer proc)))
            (with-current-buffer (process-buffer proc)
              (sidekick-vibe--on-message proc msg))))))))

(defun sidekick-vibe--on-message (proc msg)
  "Handle MSG, one JSON-RPC message from PROC, in its conversation buffer."
  (let-alist msg
    (cond
     ;; A response to one of our requests.
     ((and .id (not .method))
      (let* ((table (process-get proc 'sidekick-vibe-pending))
             (entry (gethash .id table)))
        (remhash .id table)
        (when .error
          (sidekick-vibe--notice
           (format "%s failed: %s" (or (car entry) "request")
                   (or (alist-get 'message .error) .error))))
        ;; Always answer, with nil on error: a failed `session/prompt'
        ;; must still end the turn, or the queue would stall.
        (when (cdr entry) (funcall (cdr entry) (unless .error .result)))))
     ;; A request from vibe, which waits for our answer.
     (.id
      (if (equal .method "session/request_permission")
          (sidekick-vibe--permission proc .id .params)
        (sidekick-vibe--send
         proc `((id . ,.id)
                (error . ((code . -32601)
                          (message . ,(concat "unsupported: " .method))))))))
     ((equal .method "session/update")
      (sidekick-vibe--update proc (alist-get 'update .params))))))

;;; Session lifecycle ----------------------------------------------------------

(defun sidekick-vibe--mcp-servers (id)
  "The ACP `mcpServers' list wiring session ID to the sidekick server."
  (vector `((type . "http")
            (name . "sidekick")
            (url . ,(format "%s/mcp/%d" sidekick-server-url id))
            (headers . []))))

(defun sidekick-vibe-spawn (root id &optional resume)
  "Run vibe for project ROOT keyed by ID; return its conversation buffer.
ID keys the session's MCP endpoint on the sidekick server.  With RESUME
non-nil, ask which of ROOT's past vibe sessions to load once vibe lists
them, instead of starting a new one.  The buffer is not displayed."
  (unless (executable-find (car sidekick-vibe-command))
    (error "sidekick: %s not found in PATH; install Mistral Vibe or set `sidekick-vibe-command'"
           (car sidekick-vibe-command)))
  (let* ((rules (sidekick-vibe--instructions))
         (name (sidekick--project-name root))
         (default-directory root)
         (buffer (get-buffer-create (format "*vibe:%s*" name))))
    (with-current-buffer buffer
      (sidekick-conversation-mode)
      (setq mode-name "Vibe")
      (sidekick-render-reset)
      (setq sidekick--conv-root root))
    (let ((proc (make-process
                 :name (format "vibe:%s" name)
                 :buffer buffer
                 :command sidekick-vibe-command
                 ;; vibe-acp refuses a stdout that is not a pipe.
                 :connection-type 'pipe
                 :coding 'utf-8-unix
                 :noquery t
                 :stderr (get-buffer-create (format " *vibe-stderr:%s*" name))
                 :filter #'sidekick-vibe--filter
                 :sentinel #'sidekick-vibe--sentinel)))
      ;; Read now, so a missing or reshaped monitor.md fails the setup
      ;; instead of the first ping.
      (process-put proc 'sidekick-vibe-rules rules)
      (process-put proc 'sidekick-vibe-pending (make-hash-table))
      (process-put proc 'sidekick-vibe-tools (make-hash-table :test 'equal))
      (sidekick-vibe--request
       proc "initialize"
       '((protocolVersion . 1)
         (clientCapabilities . ((fs . ((readTextFile . :false)
                                       (writeTextFile . :false)))
                                (terminal . :false)))
         (clientInfo . ((name . "sidekick") (version . "0.1.0"))))
       (lambda (result)
         (when result
           (if resume
               (sidekick-vibe--pick-session proc root id)
             (sidekick-vibe--new-session proc root id))))))
    buffer))

(defun sidekick-vibe--new-session (proc root id)
  "Open a fresh vibe session in ROOT on PROC, wired to sidekick session ID."
  (sidekick-vibe--request
   proc "session/new"
   `((cwd . ,root) (mcpServers . ,(sidekick-vibe--mcp-servers id)))
   (lambda (result)
     (when result
       (process-put proc 'sidekick-vibe-session (alist-get 'sessionId result))
       (sidekick-vibe--next proc)))))

(defun sidekick-vibe--pick-session (proc root id)
  "Ask which past vibe session of ROOT to load on PROC, then load it.
Starts a new session when ROOT has none, or none is picked."
  (sidekick-vibe--request
   proc "session/list" `((cwd . ,root))
   (lambda (result)
     (when result
       (let ((sessions (alist-get 'sessions result)))
	 ;; Out of the process filter, so the minibuffer is safe to use.
	 (run-at-time
          0 nil
          (lambda ()
            (let* ((choices
                    (mapcar (lambda (s)
                              (let-alist s
				(cons (format "%s  %s"
                                              (or (ignore-errors
                                                    (format-time-string
                                                     "%Y-%m-%d %H:%M"
                                                     (parse-iso8601-time-string .updatedAt)))
                                                  "")
                                              (truncate-string-to-width
                                               (replace-regexp-in-string
						"[ \t\n]+" " " (or .title "(untitled)"))
                                               70))
                                      .sessionId)))
                            sessions))
                   (choice (and choices
				(ignore-error quit
                                  (completing-read "Resume vibe session: "
                                                   (mapcar #'car choices) nil t))))
                   (session-id (cdr (assoc choice choices))))
              (if (not session-id)
                  (progn
                    (message "sidekick: no vibe session picked, starting a new one")
                    (sidekick-vibe--new-session proc root id))
		;; Loaded history has the instructions already.
		(process-put proc 'sidekick-vibe-instructed t)
		;; History replays as updates before the answer comes back.
		(process-put proc 'sidekick-vibe-busy t)
		(sidekick-vibe--request
		 proc "session/load"
		 `((sessionId . ,session-id) (cwd . ,root)
                   (mcpServers . ,(sidekick-vibe--mcp-servers id)))
		 (lambda (result)
                   (when result
                     (process-put proc 'sidekick-vibe-session session-id))
                   (process-put proc 'sidekick-vibe-busy nil)
                   (with-current-buffer (process-buffer proc)
                     (sidekick-vibe--close-block)
                     (sidekick--set-status nil nil))
                   (sidekick-vibe--next proc))))))))))))

(defun sidekick-vibe--sentinel (proc event)
  "Note in PROC's buffer when vibe exits, and mark the session idle.
Queued prompts are dropped: no process is left to run them."
  (unless (process-live-p proc)
    (let ((buffer (process-buffer proc))
          (queued (length (process-get proc 'sidekick-vibe-queue))))
      (process-put proc 'sidekick-vibe-queue nil)
      (process-put proc 'sidekick-vibe-busy nil)
      (when (buffer-live-p buffer)
        (with-current-buffer buffer
          (sidekick-vibe--close-block)
          (sidekick--set-status nil nil)
          (sidekick-vibe--notice (format "vibe exited (%s)" (string-trim event)))
          (when (> queued 0)
            (sidekick-vibe--notice
             (format "dropped %d queued prompt%s"
                     queued (if (= queued 1) "" "s")))))))))

;;; Prompting ------------------------------------------------------------------

(defun sidekick-vibe--proc (session)
  "The live vibe process of SESSION, a `sidekick--sessions' plist, or nil."
  (let* ((buffer (plist-get session :buffer))
         (proc (and (buffer-live-p buffer) (get-buffer-process buffer))))
    (and (process-live-p proc) proc)))

(defun sidekick-vibe-prompt (session text &optional label)
  "Send TEXT to SESSION's vibe as a turn, once vibe is free.
The turn is shown in the conversation as LABEL, or TEXT itself."
  (let ((proc (or (sidekick-vibe--proc session)
                  (error "sidekick: %s has no live vibe process"
                         (buffer-name (plist-get session :buffer))))))
    (process-put proc 'sidekick-vibe-queue
                 (append (process-get proc 'sidekick-vibe-queue)
                         (list (cons text (or label text)))))
    (sidekick-vibe--next proc)))

(defun sidekick-vibe-notify (session buf file region)
  "Tell SESSION's vibe that BUF, visiting FILE, has a request for it.
REGION, when non-empty, is the code the user selected, with its location."
  (sidekick-vibe-prompt
   session
   (concat (format "Buffer `%s`%s needs your attention."
                   buf (if (string-empty-p file) "" (format " (%s)" file)))
           region)
   (format "notify %s" buf)))

(defun sidekick-vibe--next (proc)
  "Start the next queued turn on PROC, unless vibe is busy or not ready."
  (let ((session-id (process-get proc 'sidekick-vibe-session))
        (queue (process-get proc 'sidekick-vibe-queue)))
    (when (and session-id queue (not (process-get proc 'sidekick-vibe-busy)))
      (pcase-let ((`(,text . ,label) (car queue)))
        (process-put proc 'sidekick-vibe-queue (cdr queue))
        (process-put proc 'sidekick-vibe-busy t)
        (unless (process-get proc 'sidekick-vibe-instructed)
          (process-put proc 'sidekick-vibe-instructed t)
          (setq text (concat (process-get proc 'sidekick-vibe-rules)
                             "\n\n---\n\n" text)))
        (with-current-buffer (process-buffer proc)
          (sidekick-vibe--close-block)
          (sidekick-render-user-prompt label)
          (sidekick--set-status t nil))
        (sidekick-vibe--request
         proc "session/prompt"
         `((sessionId . ,session-id)
           (prompt . [((type . "text") (text . ,text))]))
         (lambda (result) (sidekick-vibe--turn-end proc result)))))))

(defun sidekick-vibe--turn-end (proc result)
  "Close the turn PROC just finished, with RESULT, and start the next one."
  (process-put proc 'sidekick-vibe-busy nil)
  (with-current-buffer (process-buffer proc)
    (sidekick-vibe--close-block)
    (sidekick--set-status nil nil)
    (let ((reason (alist-get 'stopReason result))
          (tokens (process-get proc 'sidekick-vibe-turn-tokens)))
      (unless (bolp) (sidekick--conv-insert "\n"))
      (if (equal reason "cancelled")
          (sidekick--conv-insert "⨯ interrupted\n" 'sidekick-notice-face)
        (sidekick--conv-insert
         (concat (if tokens (format "  %s tokens" (sidekick--humanize tokens)) " ")
                 (unless (member reason '(nil "end_turn"))
                   (format " · %s" reason))
                 "\n")
         'sidekick-footer-face))))
  (sidekick-vibe--next proc))

(defun sidekick-vibe-interrupt (session)
  "Cancel the turn SESSION's vibe is running, if any.
Queued prompts are kept; the next one starts once vibe ends the turn."
  (let ((proc (sidekick-vibe--proc session)))
    (when-let* ((session-id (and proc (process-get proc 'sidekick-vibe-session))))
      (sidekick-vibe--send
       proc `((method . "session/cancel")
              (params . ((sessionId . ,session-id))))))))

;;; Permissions ----------------------------------------------------------------

(defun sidekick-vibe--sidekick-tool-p (name)
  "Whether NAME, as vibe reports a tool, is one of the sidekick MCP tools."
  (and (stringp name) (string-match-p "\\`\\(mcp[._]\\)?sidekick[._/]" name)))

(defun sidekick-vibe--option (options &rest kinds)
  "The id of the first of OPTIONS whose kind is the first of KINDS found."
  (seq-some (lambda (kind)
              (alist-get 'optionId
                         (seq-find (lambda (o) (equal (alist-get 'kind o) kind))
                                   options)))
            kinds))

(defun sidekick-vibe--permission (proc id params)
  "Answer vibe's permission request ID, with PARAMS, on PROC.
See `sidekick-vibe-permission'."
  (let-alist params
    (let* ((call-id (alist-get 'toolCallId .toolCall))
           (known (gethash call-id (process-get proc 'sidekick-vibe-tools)))
           (tool (or (alist-get 'tool_name (alist-get '_meta .toolCall))
                     (car known)))
           (title (or (alist-get 'title .toolCall) (cdr known) tool "a tool"))
           (options .options)
           (answer (lambda (option-id)
                     (sidekick-vibe--send
                      proc `((id . ,id)
                             (result . ((outcome . ,(if option-id
                                                        `((outcome . "selected")
                                                          (optionId . ,option-id))
                                                      '((outcome . "cancelled")))))))))))
      (cond
       ((or (sidekick-vibe--sidekick-tool-p tool)
            (eq sidekick-vibe-permission 'allow))
        ;; "allow_always" is the session-wide grant; prefer it over the
        ;; permanent one, which would write to the user's vibe config.
        (funcall answer (or (seq-some (lambda (o)
                                        (and (equal (alist-get 'optionId o) "allow_always")
                                             "allow_always"))
                                      options)
                            (sidekick-vibe--option options "allow_once"))))
       ((eq sidekick-vibe-permission 'deny)
        (sidekick-vibe--notice (format "denied: %s" title))
        (funcall answer (sidekick-vibe--option options "reject_once")))
       (t
        (run-at-time
         0 nil
         (lambda ()
           (let* ((names (mapcar (lambda (o) (alist-get 'name o)) options))
                  (choice (ignore-error quit
                            (completing-read (format "vibe wants to run %s: " title)
                                             names nil t)))
                  (option (seq-find (lambda (o) (equal (alist-get 'name o) choice))
                                    options)))
             (funcall answer
                      (if option
                          (alist-get 'optionId option)
                        (sidekick-vibe--option options "reject_once")))))))))))

;;; Rendering ------------------------------------------------------------------

(defun sidekick-vibe--notice (text)
  "Append TEXT as a notice line to the current conversation buffer."
  (sidekick-vibe--close-block)
  (unless (bolp) (sidekick--conv-insert "\n"))
  (sidekick--conv-insert (concat "! " text "\n") 'sidekick-notice-face))

(defun sidekick-vibe--close-block ()
  "Finish the block being streamed: fontify an answer, or close a fold."
  (pcase sidekick--cur-block
    ('text
     (when (and sidekick--answer-beg (marker-position sidekick--answer-beg))
       (sidekick--fontify-markdown sidekick--answer-beg (point-max)))
     (setq sidekick--answer-beg nil))
    ('thinking (sidekick--fold-end)))
  (setq sidekick--cur-block nil))

(defun sidekick-vibe--open-block (kind)
  "Make KIND, `text', `thinking' or `user', the block being streamed."
  (unless (eq sidekick--cur-block kind)
    (sidekick-vibe--close-block)
    (setq sidekick--cur-block kind)
    (pcase kind
      ('text
       (unless (bolp) (sidekick--conv-insert "\n"))
       (setq sidekick--answer-beg (copy-marker (point-max))))
      ('thinking (sidekick--fold-begin "thinking"))
      ('user
       (unless (bobp) (sidekick--conv-insert "\n"))
       (sidekick--conv-insert "› " 'sidekick-prompt-face)))))

(defun sidekick-vibe--content-text (content)
  "The text in CONTENT, an ACP content block or a list of blocks."
  (cond
   ((null content) nil)
   ((stringp content) content)
   ((alist-get 'text content))
   ((listp content)
    (string-join
     (seq-filter #'stringp
                 (mapcar (lambda (block)
                           (or (alist-get 'text block)
                               (alist-get 'text (alist-get 'content block))))
                         content))
     "\n"))))

(defun sidekick-vibe--update (proc update)
  "Render UPDATE, the payload of a `session/update' from PROC."
  (let-alist update
    (pcase .sessionUpdate
      ("agent_message_chunk"
       (when-let* ((text .content.text))
         (sidekick-vibe--open-block 'text)
         (sidekick--conv-insert text 'sidekick-answer-face)))
      ("agent_thought_chunk"
       (when-let* ((text .content.text))
         (sidekick-vibe--open-block 'thinking)
         (sidekick--conv-insert text 'sidekick-thinking-face)))
      ;; Only sent while `session/load' replays a past conversation: our own
      ;; prompts are rendered when sent.
      ("user_message_chunk"
       (when-let* ((text .content.text))
         (sidekick-vibe--open-block 'user)
         (sidekick--conv-insert
          ;; The first prompt of a session opens with the instructions.
          (string-trim (or (cadr (split-string text "\n\n---\n\n")) text))
          'sidekick-prompt-face)))
      ("tool_call"
       (let ((tool (alist-get 'tool_name ._meta)))
         (puthash .toolCallId (cons tool .title)
                  (process-get proc 'sidekick-vibe-tools))
         (sidekick-vibe--close-block)
         (unless (bolp) (sidekick--conv-insert "\n"))
         (sidekick--conv-insert (concat "→ " (or .title tool "tool") "\n")
                                'sidekick-tool-face)))
      ("tool_call_update"
       (when (equal .status "failed")
         (let* ((known (gethash .toolCallId (process-get proc 'sidekick-vibe-tools)))
                (detail (sidekick-vibe--content-text .content))
                (line (when (and detail (not (string-empty-p detail)))
                        (truncate-string-to-width
                         (replace-regexp-in-string "[ \t\n]+" " " (string-trim detail))
                         100))))
           (sidekick-vibe--close-block)
           (unless (bolp) (sidekick--conv-insert "\n"))
           (sidekick--conv-insert
            (format "  ✗ %s failed%s\n"
                    (or .title (cdr known) (car known) "tool")
                    (if line (concat ": " line) ""))
            'sidekick-notice-face))))
      ("plan"
       (sidekick-vibe--close-block)
       (sidekick--fold-begin "plan")
       (dolist (entry .entries)
         (let-alist entry
           (sidekick--conv-insert
            (format "%s %s\n"
                    (pcase .status ("completed" "✓") ("in_progress" "…") (_ "·"))
                    .content)
            'sidekick-footer-face)))
       (sidekick--fold-end))
      ("usage_update"
       (when-let* ((tokens (alist-get 'lastTurnTotalTokens ._meta)))
         (process-put proc 'sidekick-vibe-turn-tokens tokens)))
      (_ nil))))

(provide 'sidekick-vibe)

;;; sidekick-vibe.el ends here
