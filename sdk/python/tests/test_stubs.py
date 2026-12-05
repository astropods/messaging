from astropods_messaging.astro.messaging.v1 import (
    feedback_pb2,
    message_pb2,
    response_pb2,
    service_pb2_grpc,
    trace_pb2,
)


def test_message_roundtrip():
    msg = message_pb2.Message(
        id="test-id",
        platform="test",
        content="hello",
        conversation_id="conv-1",
    )
    serialized = msg.SerializeToString()
    restored = message_pb2.Message()
    restored.ParseFromString(serialized)
    assert restored.id == "test-id"
    assert restored.content == "hello"
    assert restored.conversation_id == "conv-1"


def test_user_roundtrip():
    user = message_pb2.User(id="user-1", username="testuser", email="test@example.com")
    serialized = user.SerializeToString()
    restored = message_pb2.User()
    restored.ParseFromString(serialized)
    assert restored.id == "user-1"
    assert restored.username == "testuser"


def test_service_servicer_has_expected_methods():
    assert hasattr(service_pb2_grpc.AgentMessagingServicer, "ProcessMessage")
    assert hasattr(service_pb2_grpc.AgentMessagingServicer, "ProcessConversation")
    assert hasattr(service_pb2_grpc.AgentMessagingServicer, "HealthCheck")


def test_platform_context_event_kind_and_bot_user_id():
    """event_kind + bot_user_id let agents distinguish how a message arrived
    (DM, app_mention, observed, etc.) and detect bot mentions on any path."""
    pc = message_pb2.PlatformContext(
        message_id="ts.1",
        channel_id="C123",
        thread_id="ts.1",
        thread_root_id="ts.0",
        event_kind=message_pb2.PlatformContext.EVENT_KIND_THREAD_REPLY,
        bot_user_id="UBOT",
    )
    serialized = pc.SerializeToString()
    restored = message_pb2.PlatformContext()
    restored.ParseFromString(serialized)
    assert restored.event_kind == message_pb2.PlatformContext.EVENT_KIND_THREAD_REPLY
    assert restored.thread_root_id == "ts.0"
    assert restored.bot_user_id == "UBOT"


def test_platform_context_event_kind_default_is_unspecified():
    """Existing code that does not set event_kind reads back as UNSPECIFIED."""
    pc = message_pb2.PlatformContext(message_id="ts.1", channel_id="C1")
    assert pc.event_kind == message_pb2.PlatformContext.EVENT_KIND_UNSPECIFIED
    assert pc.thread_root_id == ""
    assert pc.bot_user_id == ""


def test_trace_context_roundtrip():
    trace = trace_pb2.TraceContext(
        traceparent="00-0123456789abcdef0123456789abcdef-0123456789abcdef-01",
        tracestate="vendor=value",
    )
    serialized = trace.SerializeToString()
    restored = trace_pb2.TraceContext()
    restored.ParseFromString(serialized)
    assert restored.traceparent == trace.traceparent
    assert restored.tracestate == "vendor=value"


def test_agent_response_trace_context_roundtrip():
    response = response_pb2.AgentResponse(
        conversation_id="conv-1",
        response_id="resp-1",
        trace_context=trace_pb2.TraceContext(
            traceparent="00-0123456789abcdef0123456789abcdef-0123456789abcdef-01"
        ),
        content=response_pb2.ContentChunk(
            type=response_pb2.ContentChunk.ChunkType.Value("DELTA"),
            content="hello",
        ),
    )
    serialized = response.SerializeToString()
    restored = response_pb2.AgentResponse()
    restored.ParseFromString(serialized)
    assert restored.trace_context.traceparent == response.trace_context.traceparent
    assert restored.WhichOneof("payload") == "content"
    assert restored.content.content == "hello"
    assert not hasattr(restored.content, "trace_context")


def test_platform_feedback_trace_context_roundtrip():
    feedback = feedback_pb2.PlatformFeedback(
        conversation_id="conv-1",
        response_id="resp-1",
        trace_context=trace_pb2.TraceContext(
            traceparent="00-0123456789abcdef0123456789abcdef-0123456789abcdef-01"
        ),
        text=feedback_pb2.TextFeedback(
            text="useful answer",
            prompt="What did you think of this reply?",
        ),
    )
    serialized = feedback.SerializeToString()
    restored = feedback_pb2.PlatformFeedback()
    restored.ParseFromString(serialized)
    assert restored.trace_context.traceparent == feedback.trace_context.traceparent
    assert restored.WhichOneof("feedback") == "text"
    assert restored.text.text == "useful answer"


def test_message_history_roundtrip_keeps_an_empty_history_present():
    from astropods_messaging import ConversationHistory, HistoryMessage

    msg = message_pb2.Message(
        conversation_id="conv-1",
        history=ConversationHistory(
            messages=[HistoryMessage(id="m1", role="user", content="hi")],
            is_complete=True,
        ),
    )
    restored = message_pb2.Message()
    restored.ParseFromString(msg.SerializeToString())
    assert restored.HasField("history")
    assert [(m.role, m.content) for m in restored.history.messages] == [("user", "hi")]
    assert restored.history.is_complete

    reset = message_pb2.Message(conversation_id="conv-1", history=ConversationHistory())
    restored = message_pb2.Message()
    restored.ParseFromString(reset.SerializeToString())
    assert restored.HasField("history"), "an empty history means 'no earlier turns' and must survive the wire"
    assert not message_pb2.Message().HasField("history")



def test_message_model_and_agent_models_roundtrip():
    from astropods_messaging.astro.messaging.v1 import config_pb2

    msg = message_pb2.Message(conversation_id="conv-1", model="claude-opus-4-7")
    assert message_pb2.Message.FromString(msg.SerializeToString()).model == "claude-opus-4-7"
    assert message_pb2.Message().model == ""

    config = config_pb2.AgentConfig(models=["claude-sonnet-4-6", "claude-opus-4-7"])
    assert list(config_pb2.AgentConfig.FromString(config.SerializeToString()).models) == ["claude-sonnet-4-6", "claude-opus-4-7"]


def test_steer_feedback_outcome_and_config_roundtrip():
    from astropods_messaging.astro.messaging.v1 import config_pb2

    feedback = feedback_pb2.PlatformFeedback(
        conversation_id="conv-s",
        steer=feedback_pb2.SteerMessage(message_id="q-1", content="focus on cost"),
    )
    restored = feedback_pb2.PlatformFeedback.FromString(feedback.SerializeToString())
    assert restored.WhichOneof("feedback") == "steer"
    assert restored.steer.content == "focus on cost"

    outcome = response_pb2.AgentResponse(
        conversation_id="conv-s",
        steer_outcome=response_pb2.SteerOutcome(message_id="q-1", delivered=False, reason="finished"),
    )
    restored = response_pb2.AgentResponse.FromString(outcome.SerializeToString())
    assert restored.WhichOneof("payload") == "steer_outcome"
    assert restored.steer_outcome.reason == "finished"

    config = config_pb2.AgentConfig(supports_steering=True)
    assert config_pb2.AgentConfig.FromString(config.SerializeToString()).supports_steering
