-- Atomic, idempotent PostgreSQL UUID v4 (or any non-v7 UUID) -> RFC 9562 UUID v7 migration.
-- Preserves each row's created_at millisecond timestamp, relational integrity (all FKs),
-- UUID[] array order, chat direct_pair_key (LEAST:GREATEST), and chat_calls.room_name.
-- Never touches chat_attachments.storage_key or chat_conversations.avatar_url so stored files remain valid.
DO $$
DECLARE
    v_has_legacy BOOLEAN := FALSE;
    v_fk RECORD;
    v_remaining BOOLEAN := FALSE;
BEGIN
    SELECT EXISTS (
        SELECT 1 FROM users WHERE substring(id::text, 15, 1) <> '7'
        UNION ALL
        SELECT 1 FROM password_reset_tokens WHERE substring(id::text, 15, 1) <> '7'
        UNION ALL
        SELECT 1 FROM email_verification_tokens WHERE substring(id::text, 15, 1) <> '7'
        UNION ALL
        SELECT 1 FROM posts WHERE substring(id::text, 15, 1) <> '7'
        UNION ALL
        SELECT 1 FROM blogs WHERE substring(id::text, 15, 1) <> '7'
        UNION ALL
        SELECT 1 FROM interviews WHERE substring(id::text, 15, 1) <> '7'
        UNION ALL
        SELECT 1 FROM comments WHERE substring(id::text, 15, 1) <> '7'
        UNION ALL
        SELECT 1 FROM notifications WHERE substring(id::text, 15, 1) <> '7'
        UNION ALL
        SELECT 1 FROM chat_conversations WHERE substring(id::text, 15, 1) <> '7'
        UNION ALL
        SELECT 1 FROM chat_messages WHERE substring(id::text, 15, 1) <> '7'
        UNION ALL
        SELECT 1 FROM chat_calls WHERE substring(id::text, 15, 1) <> '7'
        UNION ALL
        SELECT 1 FROM chat_attachments WHERE substring(id::text, 15, 1) <> '7'
    ) INTO v_has_legacy;

    IF NOT v_has_legacy THEN
        RETURN;
    END IF;

    DROP TABLE IF EXISTS _cnc_uuidv7_map;
    CREATE TEMP TABLE _cnc_uuidv7_map (
        tbl TEXT NOT NULL,
        old_id UUID NOT NULL,
        new_id UUID NOT NULL,
        PRIMARY KEY (tbl, old_id),
        UNIQUE (tbl, new_id)
    ) ON COMMIT DROP;

    INSERT INTO _cnc_uuidv7_map (tbl, old_id, new_id)
    SELECT 'users', id, cnc_uuidv4_to_v7('users', id, COALESCE(created_at, NOW()))
    FROM users WHERE substring(id::text, 15, 1) <> '7'
    UNION ALL
    SELECT 'password_reset_tokens', id, cnc_uuidv4_to_v7('password_reset_tokens', id, COALESCE(created_at, NOW()))
    FROM password_reset_tokens WHERE substring(id::text, 15, 1) <> '7'
    UNION ALL
    SELECT 'email_verification_tokens', id, cnc_uuidv4_to_v7('email_verification_tokens', id, COALESCE(created_at, NOW()))
    FROM email_verification_tokens WHERE substring(id::text, 15, 1) <> '7'
    UNION ALL
    SELECT 'posts', id, cnc_uuidv4_to_v7('posts', id, COALESCE(created_at, NOW()))
    FROM posts WHERE substring(id::text, 15, 1) <> '7'
    UNION ALL
    SELECT 'blogs', id, cnc_uuidv4_to_v7('blogs', id, COALESCE(created_at, NOW()))
    FROM blogs WHERE substring(id::text, 15, 1) <> '7'
    UNION ALL
    SELECT 'interviews', id, cnc_uuidv4_to_v7('interviews', id, COALESCE(created_at, NOW()))
    FROM interviews WHERE substring(id::text, 15, 1) <> '7'
    UNION ALL
    SELECT 'comments', id, cnc_uuidv4_to_v7('comments', id, COALESCE(created_at, NOW()))
    FROM comments WHERE substring(id::text, 15, 1) <> '7'
    UNION ALL
    SELECT 'notifications', id, cnc_uuidv4_to_v7('notifications', id, COALESCE(created_at, NOW()))
    FROM notifications WHERE substring(id::text, 15, 1) <> '7'
    UNION ALL
    SELECT 'chat_conversations', id, cnc_uuidv4_to_v7('chat_conversations', id, COALESCE(created_at, NOW()))
    FROM chat_conversations WHERE substring(id::text, 15, 1) <> '7'
    UNION ALL
    SELECT 'chat_messages', id, cnc_uuidv4_to_v7('chat_messages', id, COALESCE(created_at, NOW()))
    FROM chat_messages WHERE substring(id::text, 15, 1) <> '7'
    UNION ALL
    SELECT 'chat_calls', id, cnc_uuidv4_to_v7('chat_calls', id, COALESCE(created_at, NOW()))
    FROM chat_calls WHERE substring(id::text, 15, 1) <> '7'
    UNION ALL
    SELECT 'chat_attachments', id, cnc_uuidv4_to_v7('chat_attachments', id, COALESCE(created_at, NOW()))
    FROM chat_attachments WHERE substring(id::text, 15, 1) <> '7';

    DROP TABLE IF EXISTS _cnc_uuidv7_saved_fks;
    CREATE TEMP TABLE _cnc_uuidv7_saved_fks (
        rel regclass NOT NULL,
        conname NAME NOT NULL,
        condef TEXT NOT NULL
    ) ON COMMIT DROP;

    INSERT INTO _cnc_uuidv7_saved_fks (rel, conname, condef)
    SELECT
        c.oid::regclass,
        con.conname,
        pg_get_constraintdef(con.oid)
    FROM pg_constraint con
    JOIN pg_class c ON c.oid = con.conrelid
    JOIN pg_namespace n ON n.oid = c.relnamespace
    WHERE n.nspname = current_schema()
      AND con.contype = 'f'
      AND c.relname = ANY (ARRAY[
          'users',
          'password_reset_tokens',
          'email_verification_tokens',
          'posts',
          'post_slug_history',
          'blogs',
          'cvs',
          'interviews',
          'comments',
          'notifications',
          'chat_conversations',
          'chat_members',
          'chat_messages',
          'chat_calls',
          'chat_call_participants',
          'chat_attachments',
          'chat_message_reactions',
          'minigame_guest_profiles',
          'minigame_monopoly_match_players'
      ])
    ORDER BY c.relname, con.conname;

    FOR v_fk IN SELECT rel, conname FROM _cnc_uuidv7_saved_fks LOOP
        EXECUTE format('ALTER TABLE %s DROP CONSTRAINT %I', v_fk.rel, v_fk.conname);
    END LOOP;

    -- 1. users
    UPDATE users AS u
    SET id = m.new_id
    FROM _cnc_uuidv7_map m
    WHERE m.tbl = 'users' AND m.old_id = u.id;

    -- 1b. password_reset_tokens
    UPDATE password_reset_tokens AS t
    SET
        id = s.new_id,
        user_id = s.new_user_id
    FROM (
        SELECT
            src.id AS orig_id,
            COALESCE(m_self.new_id, src.id) AS new_id,
            COALESCE(m_user.new_id, src.user_id) AS new_user_id
        FROM password_reset_tokens src
        LEFT JOIN _cnc_uuidv7_map m_self ON m_self.tbl = 'password_reset_tokens' AND m_self.old_id = src.id
        LEFT JOIN _cnc_uuidv7_map m_user ON m_user.tbl = 'users' AND m_user.old_id = src.user_id
        WHERE m_self.new_id IS NOT NULL OR m_user.new_id IS NOT NULL
    ) AS s
    WHERE t.id = s.orig_id;

    -- 1c. email_verification_tokens
    UPDATE email_verification_tokens AS t
    SET
        id = s.new_id,
        user_id = s.new_user_id
    FROM (
        SELECT
            src.id AS orig_id,
            COALESCE(m_self.new_id, src.id) AS new_id,
            COALESCE(m_user.new_id, src.user_id) AS new_user_id
        FROM email_verification_tokens src
        LEFT JOIN _cnc_uuidv7_map m_self ON m_self.tbl = 'email_verification_tokens' AND m_self.old_id = src.id
        LEFT JOIN _cnc_uuidv7_map m_user ON m_user.tbl = 'users' AND m_user.old_id = src.user_id
        WHERE m_self.new_id IS NOT NULL OR m_user.new_id IS NOT NULL
    ) AS s
    WHERE t.id = s.orig_id;

    -- 2. posts
    UPDATE posts AS p
    SET
        id = s.new_id,
        user_id = s.new_user_id
    FROM (
        SELECT
            src.id AS orig_id,
            COALESCE(m_self.new_id, src.id) AS new_id,
            COALESCE(m_user.new_id, src.user_id) AS new_user_id
        FROM posts src
        LEFT JOIN _cnc_uuidv7_map m_self ON m_self.tbl = 'posts' AND m_self.old_id = src.id
        LEFT JOIN _cnc_uuidv7_map m_user ON m_user.tbl = 'users' AND m_user.old_id = src.user_id
        WHERE m_self.new_id IS NOT NULL OR m_user.new_id IS NOT NULL
    ) AS s
    WHERE p.id = s.orig_id;

    -- 2b. post_slug_history
    UPDATE post_slug_history AS h
    SET post_id = m.new_id
    FROM _cnc_uuidv7_map m
    WHERE m.tbl = 'posts' AND m.old_id = h.post_id;

    -- 3. blogs
    UPDATE blogs AS b
    SET
        id = s.new_id,
        user_id = s.new_user_id
    FROM (
        SELECT
            src.id AS orig_id,
            COALESCE(m_self.new_id, src.id) AS new_id,
            COALESCE(m_user.new_id, src.user_id) AS new_user_id
        FROM blogs src
        LEFT JOIN _cnc_uuidv7_map m_self ON m_self.tbl = 'blogs' AND m_self.old_id = src.id
        LEFT JOIN _cnc_uuidv7_map m_user ON m_user.tbl = 'users' AND m_user.old_id = src.user_id
        WHERE m_self.new_id IS NOT NULL OR m_user.new_id IS NOT NULL
    ) AS s
    WHERE b.id = s.orig_id;

    -- 4. cvs
    UPDATE cvs AS cv
    SET user_id = m.new_id
    FROM _cnc_uuidv7_map m
    WHERE m.tbl = 'users' AND m.old_id = cv.user_id;

    -- 5. interviews (scalar IDs + helpful_user_ids array preserving order)
    UPDATE interviews AS i
    SET
        id = s.new_id,
        user_id = s.new_user_id
    FROM (
        SELECT
            src.id AS orig_id,
            COALESCE(m_self.new_id, src.id) AS new_id,
            COALESCE(m_user.new_id, src.user_id) AS new_user_id
        FROM interviews src
        LEFT JOIN _cnc_uuidv7_map m_self ON m_self.tbl = 'interviews' AND m_self.old_id = src.id
        LEFT JOIN _cnc_uuidv7_map m_user ON m_user.tbl = 'users' AND m_user.old_id = src.user_id
        WHERE m_self.new_id IS NOT NULL OR m_user.new_id IS NOT NULL
    ) AS s
    WHERE i.id = s.orig_id;

    UPDATE interviews AS i
    SET helpful_user_ids = COALESCE(mapped.ids, '{}'::uuid[])
    FROM (
        SELECT
            src.id AS interview_id,
            ARRAY(
                SELECT COALESCE(m.new_id, elem.val)
                FROM unnest(src.helpful_user_ids) WITH ORDINALITY AS elem(val, ord)
                LEFT JOIN _cnc_uuidv7_map m ON m.tbl = 'users' AND m.old_id = elem.val
                ORDER BY elem.ord
            ) AS ids
        FROM interviews src
        WHERE cardinality(src.helpful_user_ids) > 0
    ) AS mapped
    WHERE i.id = mapped.interview_id
      AND i.helpful_user_ids IS DISTINCT FROM mapped.ids;

    -- 6. comments (scalar/self-FK IDs + like_user_ids array preserving order)
    UPDATE comments AS c
    SET
        id = s.new_id,
        post_id = s.new_post_id,
        user_id = s.new_user_id,
        parent_id = s.new_parent_id,
        reply_to_comment_id = s.new_reply_to_comment_id,
        reply_to_user_id = s.new_reply_to_user_id
    FROM (
        SELECT
            src.id AS orig_id,
            COALESCE(m_self.new_id, src.id) AS new_id,
            COALESCE(m_post.new_id, src.post_id) AS new_post_id,
            COALESCE(m_user.new_id, src.user_id) AS new_user_id,
            COALESCE(m_parent.new_id, src.parent_id) AS new_parent_id,
            COALESCE(m_rcomment.new_id, src.reply_to_comment_id) AS new_reply_to_comment_id,
            COALESCE(m_ruser.new_id, src.reply_to_user_id) AS new_reply_to_user_id
        FROM comments src
        LEFT JOIN _cnc_uuidv7_map m_self ON m_self.tbl = 'comments' AND m_self.old_id = src.id
        LEFT JOIN _cnc_uuidv7_map m_post ON m_post.tbl = 'posts' AND m_post.old_id = src.post_id
        LEFT JOIN _cnc_uuidv7_map m_user ON m_user.tbl = 'users' AND m_user.old_id = src.user_id
        LEFT JOIN _cnc_uuidv7_map m_parent ON m_parent.tbl = 'comments' AND m_parent.old_id = src.parent_id
        LEFT JOIN _cnc_uuidv7_map m_rcomment ON m_rcomment.tbl = 'comments' AND m_rcomment.old_id = src.reply_to_comment_id
        LEFT JOIN _cnc_uuidv7_map m_ruser ON m_ruser.tbl = 'users' AND m_ruser.old_id = src.reply_to_user_id
        WHERE m_self.new_id IS NOT NULL
           OR m_post.new_id IS NOT NULL
           OR m_user.new_id IS NOT NULL
           OR m_parent.new_id IS NOT NULL
           OR m_rcomment.new_id IS NOT NULL
           OR m_ruser.new_id IS NOT NULL
    ) AS s
    WHERE c.id = s.orig_id;

    UPDATE comments AS c
    SET like_user_ids = COALESCE(mapped.ids, '{}'::uuid[])
    FROM (
        SELECT
            src.id AS comment_id,
            ARRAY(
                SELECT COALESCE(m.new_id, elem.val)
                FROM unnest(src.like_user_ids) WITH ORDINALITY AS elem(val, ord)
                LEFT JOIN _cnc_uuidv7_map m ON m.tbl = 'users' AND m.old_id = elem.val
                ORDER BY elem.ord
            ) AS ids
        FROM comments src
        WHERE cardinality(src.like_user_ids) > 0
    ) AS mapped
    WHERE c.id = mapped.comment_id
      AND c.like_user_ids IS DISTINCT FROM mapped.ids;

    -- 7. notifications
    UPDATE notifications AS n
    SET
        id = s.new_id,
        recipient_user_id = s.new_recipient_user_id,
        actor_user_id = s.new_actor_user_id,
        post_id = s.new_post_id,
        comment_id = s.new_comment_id
    FROM (
        SELECT
            src.id AS orig_id,
            COALESCE(m_self.new_id, src.id) AS new_id,
            COALESCE(m_rec.new_id, src.recipient_user_id) AS new_recipient_user_id,
            COALESCE(m_act.new_id, src.actor_user_id) AS new_actor_user_id,
            COALESCE(m_post.new_id, src.post_id) AS new_post_id,
            COALESCE(m_cmt.new_id, src.comment_id) AS new_comment_id
        FROM notifications src
        LEFT JOIN _cnc_uuidv7_map m_self ON m_self.tbl = 'notifications' AND m_self.old_id = src.id
        LEFT JOIN _cnc_uuidv7_map m_rec ON m_rec.tbl = 'users' AND m_rec.old_id = src.recipient_user_id
        LEFT JOIN _cnc_uuidv7_map m_act ON m_act.tbl = 'users' AND m_act.old_id = src.actor_user_id
        LEFT JOIN _cnc_uuidv7_map m_post ON m_post.tbl = 'posts' AND m_post.old_id = src.post_id
        LEFT JOIN _cnc_uuidv7_map m_cmt ON m_cmt.tbl = 'comments' AND m_cmt.old_id = src.comment_id
        WHERE m_self.new_id IS NOT NULL
           OR m_rec.new_id IS NOT NULL
           OR m_act.new_id IS NOT NULL
           OR m_post.new_id IS NOT NULL
           OR m_cmt.new_id IS NOT NULL
    ) AS s
    WHERE n.id = s.orig_id;

    -- 8. chat_conversations (scalar IDs + direct_pair_key)
    UPDATE chat_conversations AS c
    SET
        id = s.new_id,
        creator_id = s.new_creator_id,
        last_message_id = s.new_last_message_id,
        last_message_sender_id = s.new_last_message_sender_id
    FROM (
        SELECT
            src.id AS orig_id,
            COALESCE(m_self.new_id, src.id) AS new_id,
            COALESCE(m_creator.new_id, src.creator_id) AS new_creator_id,
            COALESCE(m_lmsg.new_id, src.last_message_id) AS new_last_message_id,
            COALESCE(m_lsender.new_id, src.last_message_sender_id) AS new_last_message_sender_id
        FROM chat_conversations src
        LEFT JOIN _cnc_uuidv7_map m_self ON m_self.tbl = 'chat_conversations' AND m_self.old_id = src.id
        LEFT JOIN _cnc_uuidv7_map m_creator ON m_creator.tbl = 'users' AND m_creator.old_id = src.creator_id
        LEFT JOIN _cnc_uuidv7_map m_lmsg ON m_lmsg.tbl = 'chat_messages' AND m_lmsg.old_id = src.last_message_id
        LEFT JOIN _cnc_uuidv7_map m_lsender ON m_lsender.tbl = 'users' AND m_lsender.old_id = src.last_message_sender_id
        WHERE m_self.new_id IS NOT NULL
           OR m_creator.new_id IS NOT NULL
           OR m_lmsg.new_id IS NOT NULL
           OR m_lsender.new_id IS NOT NULL
    ) AS s
    WHERE c.id = s.orig_id;

    UPDATE chat_conversations AS c
    SET direct_pair_key = LEAST(r.u1, r.u2)::text || ':' || GREATEST(r.u1, r.u2)::text
    FROM (
        SELECT
            p.id,
            COALESCE(m1.new_id, p.raw_u1) AS u1,
            COALESCE(m2.new_id, p.raw_u2) AS u2
        FROM (
            SELECT
                cc.id,
                CASE
                    WHEN cc.direct_pair_key ~ '^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}:[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$'
                    THEN split_part(cc.direct_pair_key, ':', 1)::uuid
                END AS raw_u1,
                CASE
                    WHEN cc.direct_pair_key ~ '^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}:[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$'
                    THEN split_part(cc.direct_pair_key, ':', 2)::uuid
                END AS raw_u2
            FROM chat_conversations cc
            WHERE cc.direct_pair_key IS NOT NULL
        ) AS p
        LEFT JOIN _cnc_uuidv7_map m1 ON m1.tbl = 'users' AND m1.old_id = p.raw_u1
        LEFT JOIN _cnc_uuidv7_map m2 ON m2.tbl = 'users' AND m2.old_id = p.raw_u2
        WHERE p.raw_u1 IS NOT NULL
          AND p.raw_u2 IS NOT NULL
          AND (m1.new_id IS NOT NULL OR m2.new_id IS NOT NULL)
    ) AS r
    WHERE c.id = r.id;

    -- 9. chat_members
    UPDATE chat_members AS cm
    SET
        conversation_id = s.new_conv_id,
        user_id = s.new_user_id
    FROM (
        SELECT
            src.conversation_id AS orig_conv_id,
            src.user_id AS orig_user_id,
            COALESCE(m_conv.new_id, src.conversation_id) AS new_conv_id,
            COALESCE(m_user.new_id, src.user_id) AS new_user_id
        FROM chat_members src
        LEFT JOIN _cnc_uuidv7_map m_conv ON m_conv.tbl = 'chat_conversations' AND m_conv.old_id = src.conversation_id
        LEFT JOIN _cnc_uuidv7_map m_user ON m_user.tbl = 'users' AND m_user.old_id = src.user_id
        WHERE m_conv.new_id IS NOT NULL OR m_user.new_id IS NOT NULL
    ) AS s
    WHERE cm.conversation_id = s.orig_conv_id
      AND cm.user_id = s.orig_user_id;

    -- 10. chat_messages
    UPDATE chat_messages AS m
    SET
        id = s.new_id,
        conversation_id = s.new_conv_id,
        sender_id = s.new_sender_id,
        shared_post_id = s.new_shared_post_id,
        reply_to_message_id = s.new_reply_to_message_id
    FROM (
        SELECT
            src.id AS orig_id,
            COALESCE(m_self.new_id, src.id) AS new_id,
            COALESCE(m_conv.new_id, src.conversation_id) AS new_conv_id,
            COALESCE(m_sender.new_id, src.sender_id) AS new_sender_id,
            COALESCE(m_post.new_id, src.shared_post_id) AS new_shared_post_id,
            COALESCE(m_reply.new_id, src.reply_to_message_id) AS new_reply_to_message_id
        FROM chat_messages src
        LEFT JOIN _cnc_uuidv7_map m_self ON m_self.tbl = 'chat_messages' AND m_self.old_id = src.id
        LEFT JOIN _cnc_uuidv7_map m_conv ON m_conv.tbl = 'chat_conversations' AND m_conv.old_id = src.conversation_id
        LEFT JOIN _cnc_uuidv7_map m_sender ON m_sender.tbl = 'users' AND m_sender.old_id = src.sender_id
        LEFT JOIN _cnc_uuidv7_map m_post ON m_post.tbl = 'posts' AND m_post.old_id = src.shared_post_id
        LEFT JOIN _cnc_uuidv7_map m_reply ON m_reply.tbl = 'chat_messages' AND m_reply.old_id = src.reply_to_message_id
        WHERE m_self.new_id IS NOT NULL
           OR m_conv.new_id IS NOT NULL
           OR m_sender.new_id IS NOT NULL
           OR m_post.new_id IS NOT NULL
           OR m_reply.new_id IS NOT NULL
    ) AS s
    WHERE m.id = s.orig_id;

    -- 11. chat_calls (includes room_name sync for cnc-call-{id})
    UPDATE chat_calls AS t
    SET
        id = s.new_id,
        conversation_id = s.new_conv_id,
        initiator_id = s.new_initiator_id,
        room_name = CASE
            WHEN s.has_new_id AND t.room_name = 'cnc-call-' || s.orig_id::text
            THEN 'cnc-call-' || s.new_id::text
            ELSE t.room_name
        END
    FROM (
        SELECT
            src.id AS orig_id,
            (m_self.new_id IS NOT NULL) AS has_new_id,
            COALESCE(m_self.new_id, src.id) AS new_id,
            COALESCE(m_conv.new_id, src.conversation_id) AS new_conv_id,
            COALESCE(m_init.new_id, src.initiator_id) AS new_initiator_id
        FROM chat_calls src
        LEFT JOIN _cnc_uuidv7_map m_self ON m_self.tbl = 'chat_calls' AND m_self.old_id = src.id
        LEFT JOIN _cnc_uuidv7_map m_conv ON m_conv.tbl = 'chat_conversations' AND m_conv.old_id = src.conversation_id
        LEFT JOIN _cnc_uuidv7_map m_init ON m_init.tbl = 'users' AND m_init.old_id = src.initiator_id
        WHERE m_self.new_id IS NOT NULL
           OR m_conv.new_id IS NOT NULL
           OR m_init.new_id IS NOT NULL
    ) AS s
    WHERE t.id = s.orig_id;

    -- 12. chat_call_participants
    UPDATE chat_call_participants AS p
    SET
        call_id = s.new_call_id,
        user_id = s.new_user_id
    FROM (
        SELECT
            src.call_id AS orig_call_id,
            src.user_id AS orig_user_id,
            COALESCE(m_call.new_id, src.call_id) AS new_call_id,
            COALESCE(m_user.new_id, src.user_id) AS new_user_id
        FROM chat_call_participants src
        LEFT JOIN _cnc_uuidv7_map m_call ON m_call.tbl = 'chat_calls' AND m_call.old_id = src.call_id
        LEFT JOIN _cnc_uuidv7_map m_user ON m_user.tbl = 'users' AND m_user.old_id = src.user_id
        WHERE m_call.new_id IS NOT NULL OR m_user.new_id IS NOT NULL
    ) AS s
    WHERE p.call_id = s.orig_call_id
      AND p.user_id = s.orig_user_id;

    -- 13. chat_attachments (leave storage_key untouched so S3 and local files keep resolving)
    UPDATE chat_attachments AS a
    SET
        id = s.new_id,
        conversation_id = s.new_conv_id,
        message_id = s.new_msg_id,
        uploader_id = s.new_uploader_id
    FROM (
        SELECT
            src.id AS orig_id,
            COALESCE(m_self.new_id, src.id) AS new_id,
            COALESCE(m_conv.new_id, src.conversation_id) AS new_conv_id,
            COALESCE(m_msg.new_id, src.message_id) AS new_msg_id,
            COALESCE(m_user.new_id, src.uploader_id) AS new_uploader_id
        FROM chat_attachments src
        LEFT JOIN _cnc_uuidv7_map m_self ON m_self.tbl = 'chat_attachments' AND m_self.old_id = src.id
        LEFT JOIN _cnc_uuidv7_map m_conv ON m_conv.tbl = 'chat_conversations' AND m_conv.old_id = src.conversation_id
        LEFT JOIN _cnc_uuidv7_map m_msg ON m_msg.tbl = 'chat_messages' AND m_msg.old_id = src.message_id
        LEFT JOIN _cnc_uuidv7_map m_user ON m_user.tbl = 'users' AND m_user.old_id = src.uploader_id
        WHERE m_self.new_id IS NOT NULL
           OR m_conv.new_id IS NOT NULL
           OR m_msg.new_id IS NOT NULL
           OR m_user.new_id IS NOT NULL
    ) AS s
    WHERE a.id = s.orig_id;

    -- 14. chat_message_reactions
    UPDATE chat_message_reactions AS r
    SET
        message_id = s.new_msg_id,
        user_id = s.new_user_id
    FROM (
        SELECT
            src.message_id AS orig_msg_id,
            src.user_id AS orig_user_id,
            src.emoji AS orig_emoji,
            COALESCE(m_msg.new_id, src.message_id) AS new_msg_id,
            COALESCE(m_user.new_id, src.user_id) AS new_user_id
        FROM chat_message_reactions src
        LEFT JOIN _cnc_uuidv7_map m_msg ON m_msg.tbl = 'chat_messages' AND m_msg.old_id = src.message_id
        LEFT JOIN _cnc_uuidv7_map m_user ON m_user.tbl = 'users' AND m_user.old_id = src.user_id
        WHERE m_msg.new_id IS NOT NULL OR m_user.new_id IS NOT NULL
    ) AS s
    WHERE r.message_id = s.orig_msg_id
      AND r.user_id = s.orig_user_id
      AND r.emoji = s.orig_emoji;

    -- 15. minigame_guest_profiles claimed_by_user_id FK reference
    IF to_regclass('minigame_guest_profiles') IS NOT NULL THEN
        UPDATE minigame_guest_profiles AS g
        SET claimed_by_user_id = m.new_id
        FROM _cnc_uuidv7_map m
        WHERE m.tbl = 'users' AND m.old_id = g.claimed_by_user_id;
    END IF;

    -- Restore and validate all foreign key constraints
    FOR v_fk IN SELECT rel, conname, condef FROM _cnc_uuidv7_saved_fks LOOP
        EXECUTE format('ALTER TABLE %s ADD CONSTRAINT %I %s', v_fk.rel, v_fk.conname, v_fk.condef);
    END LOOP;

    -- Post-migration check: fail transaction if any non-v7 entity ID remains
    SELECT EXISTS (
        SELECT 1 FROM users WHERE substring(id::text, 15, 1) <> '7'
        UNION ALL
        SELECT 1 FROM password_reset_tokens WHERE substring(id::text, 15, 1) <> '7'
        UNION ALL
        SELECT 1 FROM email_verification_tokens WHERE substring(id::text, 15, 1) <> '7'
        UNION ALL
        SELECT 1 FROM posts WHERE substring(id::text, 15, 1) <> '7'
        UNION ALL
        SELECT 1 FROM blogs WHERE substring(id::text, 15, 1) <> '7'
        UNION ALL
        SELECT 1 FROM interviews WHERE substring(id::text, 15, 1) <> '7'
        UNION ALL
        SELECT 1 FROM comments WHERE substring(id::text, 15, 1) <> '7'
        UNION ALL
        SELECT 1 FROM notifications WHERE substring(id::text, 15, 1) <> '7'
        UNION ALL
        SELECT 1 FROM chat_conversations WHERE substring(id::text, 15, 1) <> '7'
        UNION ALL
        SELECT 1 FROM chat_messages WHERE substring(id::text, 15, 1) <> '7'
        UNION ALL
        SELECT 1 FROM chat_calls WHERE substring(id::text, 15, 1) <> '7'
        UNION ALL
        SELECT 1 FROM chat_attachments WHERE substring(id::text, 15, 1) <> '7'
    ) INTO v_remaining;

    IF v_remaining THEN
        RAISE EXCEPTION 'UUID v7 migration left unmigrated rows';
    END IF;
END $$;
