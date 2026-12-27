# frozen_string_literal: true
# Fills the throwaway forum with accounts and content for the integration tests.
# Prints one JSON object with the ids and keys the tests need. Safe to run again.
require "json"

SiteSetting.title = "Test Forum"
SiteSetting.port = ENV["FORUM_PORT"] || "8090"
SiteSetting.force_https = false
SiteSetting.bootstrap_mode_enabled = false if SiteSetting.respond_to?(:bootstrap_mode_enabled)
SiteSetting.chat_enabled = true
SiteSetting.chat_allowed_groups = "0|10" rescue SiteSetting.chat_allowed_groups = "10"
SiteSetting.direct_message_enabled_groups = "10"
SiteSetting.personal_message_enabled_groups = "10"
SiteSetting.discourse_reactions_enabled = ENV["NO_REACTIONS"] != "1"
SiteSetting.poll_enabled = true
SiteSetting.poll_create_allowed_groups = "10"
SiteSetting.min_post_length = 5
SiteSetting.min_first_post_length = 5
SiteSetting.min_personal_message_post_length = 2
SiteSetting.body_min_entropy = 1
SiteSetting.title_min_entropy = 1
SiteSetting.newuser_spam_host_threshold = 100
SiteSetting.discourse_narrative_bot_enabled = false
SiteSetting.unique_posts_mins = 0
SiteSetting.rate_limit_create_topic = 0
SiteSetting.rate_limit_create_post = 0
SiteSetting.approve_unless_allowed_groups = "10" if SiteSetting.respond_to?(:approve_unless_allowed_groups)

def person(name, admin: false)
  u = User.find_by(username: name) || User.new(username: name, email: "#{name}@example.com", name: name.capitalize)
  u.password = "correct-horse-battery-#{name}" if u.new_record?
  u.active = true
  u.approved = true
  u.trust_level = 2
  u.admin = admin
  u.save!
  u.email_tokens.update_all(confirmed: true)
  u.activate
  Group.refresh_automatic_groups!
  u.user_option.update!(chat_enabled: true)
  u.reload
end

def key_for(user)
  client = UserApiKeyClient.find_or_create_by!(client_id: "seed-#{user.username}") { |c| c.application_name = "seed" }
  client.keys.where(user_id: user.id).destroy_all
  client.keys.create!(user_id: user.id, scopes: %w[read write message_bus].map { |s| UserApiKeyScope.new(name: s) }).key
end

def topic_by(user, title, raw, **opts)
  Topic.find_by(title: title) || PostCreator.create!(user, title: title, raw: raw, **opts).topic
end

admin = person("admin1", admin: true)
alice = person("alice")
bob = person("bob")
carol = person("carol")

plans = Category.find_by(name: "Plans") || Category.create!(name: "Plans", user: admin, color: "3AB54A")
quiet = Category.find_by(name: "Quiet") || Category.create!(name: "Quiet", user: admin, color: "888888")

watched = topic_by(bob, "A topic that alice watches closely", "The **first** post, with a [link](https://example.com).", category: plans.id)
TopicUser.change(alice.id, watched.id, notification_level: TopicUser.notification_levels[:watching])
if watched.posts_count == 1
  PostCreator.create!(carol, topic_id: watched.id, raw: "[quote=\"bob, post:1, topic:#{watched.id}\"]\nThe first post\n[/quote]\n\nI agree with that :+1:")
  PostCreator.create!(alice, topic_id: watched.id, raw: "And I do as well, thanks.", reply_to_post_number: 2)
end
poll = topic_by(bob, "Where should we eat this week", "Vote please\n\n[poll type=regular results=always public=true]\n# Dinner\n* Tacos\n* Ramen\n[/poll]\n\nThanks!", category: plans.id)
TopicUser.change(alice.id, poll.id, notification_level: TopicUser.notification_levels[:tracking])
unfollowed = topic_by(carol, "Nobody but carol follows this one", "A post that should not be bridged.", category: quiet.id)
long = topic_by(bob, "A long topic with many replies in it", "Post number one of many.", category: plans.id)
TopicUser.change(alice.id, long.id, notification_level: TopicUser.notification_levels[:watching])
(long.posts_count...60).each { |i| PostCreator.create!([bob, carol][i % 2], topic_id: long.id, raw: "Reply number #{i} in the long topic.") }
pm = topic_by(bob, "A private word with alice", "Hello alice, just between us.", archetype: Archetype.private_message, target_usernames: "alice")

channel = Chat::CategoryChannel.find_by(name: "Lounge") || Chat::CategoryChannel.create!(chatable: plans, name: "Lounge", threading_enabled: true)
channel.update!(threading_enabled: true)
[alice, bob, carol].each { |u| Chat::ChannelMembershipManager.new(channel).follow(u) }

puts "SEED " + {
  url: "http://localhost:#{SiteSetting.port}",
  users: [admin, alice, bob, carol].to_h { |u| [u.username, { id: u.id, key: key_for(u), password: "correct-horse-battery-#{u.username}" }] },
  topics: { watched: watched.id, poll: poll.id, unfollowed: unfollowed.id, long: long.id, pm: pm.id },
  categories: { plans: plans.id, quiet: quiet.id },
  chat: { lounge: channel.id },
}.to_json
